package kiro

// 本文件以进程内的 Fake_ACP_Agent（conformance/fakeacp）为后端，验证 Conn 在真实形状的线上流量中工作：
// stderr 提权警告经 StderrWriter 转写、不影响 ACP 解析；未实现的入站请求自动收到 -32601 回复。

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// rpcTestInitParams 是 initialize 的最小参数（Supervisor 的正式实现见任务 14.1，这里只为驱动连接）。
func rpcTestInitParams() map[string]any {
	return map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": "prism-plugin-kiro", "version": "0.1.0"},
	}
}

// rpcTestSpawnFake 启动一个进程内 Fake 实例，并在其 stdio 之上建立 Conn；stderr 经 StderrWriter 转写到 log。
func rpcTestSpawnFake(t *testing.T, sc *fakeacp.Scenario, log *redact.Logger) (*Conn, *fakeacp.World) {
	t.Helper()
	w := fakeacp.MustWorld(sc)
	proc := w.Spawn("acp", "--agent-engine=v3")
	conn := NewConn(proc.Stdout, proc.Stdin, ConnOptions{Logger: log})
	sw := NewStderrWriter(log)
	go func() {
		_, _ = io.Copy(sw, proc.Stderr)
		_ = sw.Close()
	}()
	t.Cleanup(func() {
		_ = conn.Close()
		_ = proc.Stdin.Close()
		_ = proc.Kill()
	})
	return conn, w
}

// 覆盖：需求 5.1、5.2（Kiro 的 stderr 只作诊断文本，经 internal/redact 转写为中文日志；提权警告不影响 ACP 解析）。
func TestConnStderrDoesNotAffectParsing(t *testing.T) {
	logs := &rpcTestBuf{}
	log := redact.NewLogger(logs, redact.New())
	conn, _ := rpcTestSpawnFake(t, &fakeacp.Scenario{
		Stderr:   fakeacp.StderrSpec{ElevatedWarning: true},
		Sessions: []fakeacp.SessionSpec{{SessionID: "sess_a", Cwd: "/workspace/project", Title: "示例"}},
	}, log)

	ctx, cancel := context.WithTimeout(context.Background(), rpcTestTimeout)
	defer cancel()

	if err := conn.Call(ctx, "initialize", rpcTestInitParams(), nil); err != nil {
		t.Fatalf("stderr 有提权警告时 initialize 仍应成功：%v", err)
	}
	var list struct {
		Sessions []json.RawMessage `json:"sessions"`
	}
	if err := conn.Call(ctx, "session/list", map[string]any{}, &list); err != nil {
		t.Fatalf("session/list 失败：%v", err)
	}
	if len(list.Sessions) == 0 {
		t.Fatalf("session/list 应返回预置会话")
	}

	// stderr 的提权警告应作为诊断文本转写到日志，而不是被当作 ACP 消息解析。
	rpcTestEventually(t, func() bool {
		s := logs.String()
		return strings.Contains(s, "stderr=") && strings.Contains(s, "Administrator")
	}, "提权警告应被转写为中文诊断日志的 stderr 字段")
	if strings.Contains(logs.String(), string(msgBadLine)) {
		t.Errorf("stderr 不应被当作无法解析的 ACP 行：%q", logs.String())
	}
}

// 覆盖：需求 5.4（未实现的入站请求方法在 1 秒内收到 -32601 回复；以真实 Fake 的入站请求驱动）。
func TestConnInboundNotFoundViaFake(t *testing.T) {
	conn, w := rpcTestSpawnFake(t, &fakeacp.Scenario{
		InboundRequests: []fakeacp.InboundRequest{{Method: "fs/read_text_file", Params: json.RawMessage(`{"sessionId":"sess_x","path":"/w/a.txt"}`)}},
	}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), rpcTestTimeout)
	defer cancel()
	if err := conn.Call(ctx, "initialize", rpcTestInitParams(), nil); err != nil {
		t.Fatalf("initialize 失败：%v", err)
	}

	wctx, wcancel := context.WithTimeout(context.Background(), rpcTestTimeout)
	defer wcancel()
	log, err := w.WaitLog(wctx, func(l *fakeacp.Log) bool { return len(l.RepliesIn("fs/read_text_file")) == 1 })
	if err != nil {
		t.Fatalf("没有记录到对入站请求的回复：%v", err)
	}
	reply := log.RepliesIn("fs/read_text_file")[0]
	out := log.RequestsOut("fs/read_text_file")[0]
	if !strings.Contains(string(reply.Error), "-32601") {
		t.Errorf("入站请求的回复应为 -32601：%s", reply.Error)
	}
	if reply.Time.Sub(out.Time) > time.Second {
		t.Errorf("-32601 回复应在 1 秒内写出，用时 %v", reply.Time.Sub(out.Time))
	}
}
