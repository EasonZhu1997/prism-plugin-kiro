package fakeacp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 覆盖：需求 21.1（可执行入口 fake-kiro-cli：--version、acp --agent-engine=v3、场景文件与记录目录）。
func TestCLIExecutable(t *testing.T) {
	if testing.Short() {
		t.Skip("短测试模式下跳过构建可执行文件")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	exe, err := BuildCLI(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("version", func(t *testing.T) {
		out, err := exec.Command(exe, "--version").Output()
		if err != nil || string(out) != "kiro-cli 3.7.0\n" {
			t.Errorf("--version = %q，%v", out, err)
		}
	})

	t.Run("rejectEngine", func(t *testing.T) {
		cmd := exec.Command(exe, "acp", "--agent-engine=v3")
		cmd.Env = append(os.Environ(), EnvScenarioJSON+`={"rejectEngineV3":true}`)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 2 || !strings.Contains(stderr.String(), "--agent-engine") {
			t.Errorf("拒绝 V3 时 err = %v，stderr = %q", err, stderr.String())
		}
	})

	t.Run("acpSession", func(t *testing.T) {
		dir := t.TempDir()
		recordDir := filepath.Join(dir, "records")
		scenarioPath := filepath.Join(dir, "scenario.json")
		sc := &Scenario{
			Stderr:   StderrSpec{ElevatedWarning: true},
			Sessions: []SessionSpec{{SessionID: "sess_cli", Cwd: "/workspace/project", Title: "预置"}},
		}
		if err := sc.WriteFile(scenarioPath); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "acp", "--agent-engine=v3")
		cmd.Env = append(os.Environ(), EnvScenario+"="+scenarioPath, EnvRecordDir+"="+recordDir)
		stdin, _ := cmd.StdinPipe()
		stdoutPipe, _ := cmd.StdoutPipe()
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cmd.Process.Kill() }()
		br := bufio.NewReader(stdoutPipe)
		call := func(id int, method string, params any) json.RawMessage {
			line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
			if _, err := stdin.Write(append(line, '\n')); err != nil {
				t.Fatal(err)
			}
			for {
				raw, err := br.ReadBytes('\n')
				if err != nil {
					t.Fatalf("读取 %s 的响应失败：%v", method, err)
				}
				var m wireMsg
				if json.Unmarshal(raw, &m) != nil {
					t.Fatalf("stdout 出现无法解析的行：%q", raw)
				}
				if m.Method == "" && string(m.ID) == itoa(id) {
					if len(m.Error) > 0 {
						t.Fatalf("%s 返回错误：%s", method, m.Error)
					}
					return m.Result
				}
			}
		}
		call(1, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}, "clientInfo": map[string]any{"name": "prism-plugin-kiro", "version": "test"}})
		if list := call(2, "session/list", map[string]any{}); !strings.Contains(string(list), "sess_cli") {
			t.Errorf("session/list 应返回场景中的会话：%s", list)
		}
		var created struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(call(3, "session/new", map[string]any{"cwd": "/workspace/project", "mcpServers": []any{}}), &created)
		call(4, "session/prompt", textPrompt(created.SessionID, "你好"))
		call(5, "session/close", map[string]any{"sessionId": created.SessionID})
		_ = stdin.Close()
		done := make(chan error, 1)
		go func() {
			_, _ = io.Copy(io.Discard, br)
			done <- cmd.Wait()
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("关闭 stdin 后应以退出码 0 退出：%v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("关闭 stdin 后进程没有退出")
		}
		if !strings.HasPrefix(stderr.String(), elevatedWarning[0]) {
			t.Errorf("stderr = %q", stderr.String())
		}
		log, err := ReadLogDir(recordDir)
		if err != nil {
			t.Fatal(err)
		}
		if got := log.Methods(); !equalStrings(got, []string{"initialize", "session/list", "session/new", "session/prompt", "session/close"}) {
			t.Errorf("记录的调用顺序 = %v", got)
		}
		if got := log.OpenSessions(); len(got) != 0 {
			t.Errorf("退出时仍打开的会话 = %v", got)
		}
		if got := log.UnpairedOpens(); len(got) != 0 {
			t.Errorf("没有配对关闭的会话 = %+v", got)
		}
		starts, exits := log.Starts(), log.Exits()
		if len(starts) != 1 || !equalStrings(starts[0].Args, []string{"acp", "--agent-engine=v3"}) || len(exits) != 1 || *exits[0].ExitCode != 0 {
			t.Errorf("启动与退出记录 = %+v %+v", starts, exits)
		}
		if len(log.Unadvertised()) != 0 {
			t.Errorf("不应有未公布方法的调用")
		}
	})

	// 覆盖：需求 21.2（场景 IgnoreStdinEOF：可执行入口在 stdin 关闭后一直运行到被强制结束，不会因为没有待触发的计时器
	// 被 Go 运行时判定死锁、以退出码 2 崩溃）。
	t.Run("ignoreStdinEOF", func(t *testing.T) {
		cmd := exec.Command(exe, "acp", "--agent-engine=v3")
		cmd.Env = append(os.Environ(), EnvScenarioJSON+`={"quiet":true,"ignoreStdinEOF":true}`)
		stdin, _ := cmd.StdinPipe()
		stdoutPipe, _ := cmd.StdoutPipe()
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cmd.Process.Kill() }()
		// 先完成 initialize：读循环已经在运行，关闭 stdin 后它立即读到 EOF。
		line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
		if _, err := stdin.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
		br := bufio.NewReader(stdoutPipe)
		for {
			raw, err := br.ReadBytes('\n')
			if err != nil {
				t.Fatalf("读取 initialize 的响应失败：%v", err)
			}
			var m wireMsg
			if json.Unmarshal(raw, &m) == nil && m.Method == "" && string(m.ID) == "1" {
				break
			}
		}
		done := make(chan error, 1)
		go func() {
			_, _ = io.Copy(io.Discard, br)
			done <- cmd.Wait()
		}()
		_ = stdin.Close()
		select {
		case err := <-done:
			t.Fatalf("IgnoreStdinEOF 时关闭 stdin 后进程不应退出：%v\nstderr：%s", err, stderr.String())
		case <-time.After(500 * time.Millisecond):
		}
		if err := cmd.Process.Kill(); err != nil {
			t.Fatalf("强制结束进程失败：%v", err)
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("强制结束后进程没有退出")
		}
		if strings.Contains(stderr.String(), "deadlock") {
			t.Errorf("进程不应因死锁崩溃：%s", stderr.String())
		}
	})
}

// 覆盖：需求 21.1（Main 在进程内也能运行，场景来自环境变量；无效场景以退出码 2 报告中文错误）。
func TestMainEntry(t *testing.T) {
	env := map[string]string{EnvScenarioJSON: `{"version":"9.9.9"}`}
	var out, errOut bytes.Buffer
	if code := Main([]string{"--version"}, strings.NewReader(""), &out, &errOut, func(k string) string { return env[k] }); code != 0 || out.String() != "kiro-cli 9.9.9\n" {
		t.Errorf("Main --version = %d，%q", code, out.String())
	}
	env[EnvScenarioJSON] = `{"nope":true}`
	errOut.Reset()
	if code := Main([]string{"acp"}, strings.NewReader(""), &out, &errOut, func(k string) string { return env[k] }); code != 2 || !strings.Contains(errOut.String(), "场景无效") {
		t.Errorf("无效场景时 Main = %d，stderr %q", code, errOut.String())
	}
	// stdin 为空：读到 EOF 后以 0 退出。
	env[EnvScenarioJSON] = ""
	if code := Main([]string{"acp", "--agent-engine=v3"}, strings.NewReader(""), &out, &errOut, func(k string) string { return env[k] }); code != 0 {
		t.Errorf("stdin 关闭时 Main = %d", code)
	}
}
