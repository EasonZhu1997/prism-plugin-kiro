package fakeacp

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 本文件逐项复现可注入的异常：未登录与令牌无效、回放与历史中的 base64 图片、stderr 提权警告、
// 无法解析的输出行、进程意外退出、超过 64 MiB 的单行、拒绝 --agent-engine=v3、不公布 session/close、
// initialize 不响应、Fake 发出未实现的入站请求，以及按方法注入的错误与延迟。

// 覆盖：需求 21.2（未登录：SignInRequiredError；令牌无效与刷新失败没有 data）。
func TestAuthErrors(t *testing.T) {
	cases := []struct {
		state, prefix, errorType string
	}{
		{AuthSignedOut, "Sign in to Kiro", "SignInRequiredError"},
		{AuthTokenInvalid, "Authentication token is invalid", ""},
		{AuthRefreshFailed, "Auth refresh callback failed", ""},
	}
	for _, tc := range cases {
		t.Run(tc.state, func(t *testing.T) {
			w := MustWorld(&Scenario{Auth: AuthSpec{State: tc.state}})
			c := newClient(t, w)
			c.initialize() // 未登录时 initialize 照常返回
			_, e, _ := c.call("session/list", map[string]any{})
			if e == nil || e.Code != -32000 || !strings.HasPrefix(e.Message, tc.prefix) {
				t.Fatalf("session/list 的错误 = %+v", e)
			}
			data, _ := e.Data.(map[string]any)
			if tc.errorType == "" && e.Data != nil {
				t.Errorf("%s 不应带 data：%v", tc.state, e.Data)
			}
			if tc.errorType != "" && data["errorType"] != tc.errorType {
				t.Errorf("data.errorType = %v", data["errorType"])
			}
			if _, e, _ := c.call("authenticate", map[string]any{"methodId": "aws-builder-id"}); e != nil {
				t.Errorf("authenticate 不受登录状态影响")
			}
			w.SetAuth(AuthSignedIn)
			if _, e, _ := c.call("session/list", map[string]any{}); e != nil {
				t.Errorf("登录后 session/list 应成功：%v", e.Message)
			}
		})
	}
	t.Run("recoverAfter", func(t *testing.T) {
		w := MustWorld(&Scenario{Auth: AuthSpec{State: AuthSignedOut, RecoverAfter: 2, Methods: []string{"session/list"}}})
		c := newClient(t, w)
		c.initialize()
		if _, e, _ := c.call("session/new", map[string]any{"cwd": "/w", "mcpServers": []any{}}); e != nil {
			t.Errorf("Methods 只含 session/list 时 session/new 不受影响：%v", e.Message)
		}
		for i := 0; i < 2; i++ {
			if _, e, _ := c.call("session/list", map[string]any{}); e == nil {
				t.Errorf("第 %d 次 session/list 应返回认证错误", i+1)
			}
		}
		if _, e, _ := c.call("session/list", map[string]any{}); e != nil {
			t.Errorf("两次认证错误后应自动恢复：%v", e.Message)
		}
	})
}

// 覆盖：需求 21.2（回放与历史中带 base64 的图片；收到的图片 prompt 也原样写入正文）。
func TestImagesInReplayAndHistory(t *testing.T) {
	w := MustWorld(&Scenario{Sessions: []SessionSpec{{SessionID: "sess_img", Cwd: "/w/img", Turns: []TurnSpec{
		{User: &UserSpec{Text: "看图", Images: []ImageSpec{{MimeType: "image/png"}}}, Steps: []Step{{Type: StepMessage, Text: "红色"}}},
	}}}})
	c := newClient(t, w)
	c.initialize()
	_, during := c.load("sess_img", "/w/img", 0)
	var userMsgs []map[string]any
	var turnEnd string
	for _, m := range replayOnly(during) {
		switch m.kind() {
		case "user_message_chunk":
			userMsgs = append(userMsgs, m.update())
		case "session_info_update/turn_end":
			turnEnd = kiroField(updateRaw(m), "messageId")
		}
	}
	if len(userMsgs) != 2 {
		t.Fatalf("图片 prompt 的用户消息应有文本与图片两条：%d", len(userMsgs))
	}
	img, _ := userMsgs[1]["content"].(map[string]any)
	if img["type"] != "image" || img["mimeType"] != "image/png" || img["data"] != onePixelPNG {
		t.Errorf("回放中的图片内容块 = %v", img)
	}
	if kiroField(mustJSON(t, userMsgs[0]), "messageId") != kiroField(mustJSON(t, userMsgs[1]), "messageId") {
		t.Errorf("同一条用户消息的文本与图片应有相同的 messageId")
	}
	res, _ := c.mustCall("_kiro/session/history", map[string]any{"sessionId": "sess_img", "beforeMessageId": turnEnd, "limit": 50})
	if !strings.Contains(string(res), onePixelPNG) {
		t.Errorf("history 中应带完整的 base64 图片数据")
	}

	// 收到的图片 prompt 写入正文后，回放同样带图片数据。
	sid := c.newSession("/w/img", nil)
	data := "iVBORw0KGgo="
	c.mustCall("session/prompt", map[string]any{"sessionId": sid, "prompt": []any{
		map[string]any{"type": "image", "mimeType": "image/jpeg", "data": data},
	}})
	c.mustCall("session/close", map[string]any{"sessionId": sid})
	_, during = c.load(sid, "/w/img", 0)
	found := false
	for _, m := range replayOnly(during) {
		if m.kind() == "user_message_chunk" && strings.Contains(string(m.Params), data) && strings.Contains(string(m.Params), "image/jpeg") {
			found = true
		}
	}
	if !found {
		t.Errorf("只有图片的 prompt 在回放中应原样保留图片")
	}
	// 未公布图片能力时拒绝图片 prompt。
	w2 := MustWorld(&Scenario{Initialize: InitializeSpec{Image: Bool(false)}})
	c2 := newClient(t, w2)
	res2 := c2.initialize()
	if !strings.Contains(string(res2), `"image":false`) {
		t.Errorf("promptCapabilities.image 应为 false：%s", res2)
	}
	sid2 := c2.newSession("/w", nil)
	if _, e, _ := c2.call("session/prompt", map[string]any{"sessionId": sid2, "prompt": []any{
		map[string]any{"type": "image", "mimeType": "image/png", "data": onePixelPNG},
	}}); e == nil {
		t.Errorf("未公布图片能力时图片 prompt 应被拒绝")
	}
}

// 覆盖：需求 21.2（stderr 提权警告，不影响 ACP 输出）。
func TestStderrElevatedWarning(t *testing.T) {
	w := MustWorld(&Scenario{Stderr: StderrSpec{ElevatedWarning: true, Lines: []string{"额外的一行"}}})
	c := newClient(t, w)
	c.initialize()
	deadline := time.Now().Add(callTimeout)
	for !strings.Contains(c.stderrText(), "额外的一行") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	want := strings.Join(elevatedWarning, "\n") + "\n额外的一行\n"
	if got := c.stderrText(); got != want {
		t.Errorf("stderr = %q", got)
	}
	// 提权警告与 process_lifecycle.json 的实测逐字一致。
	data, err := os.ReadFile(filepath.Join("testdata", "process_lifecycle.json"))
	if err != nil {
		t.Fatal(err)
	}
	var lifecycle struct {
		Stderr map[string][]string `json:"stderr"`
	}
	_ = json.Unmarshal(data, &lifecycle)
	if !equalStrings(lifecycle.Stderr["p1"], elevatedWarning) {
		t.Errorf("提权警告与实测不一致：%q", lifecycle.Stderr["p1"])
	}
	for _, m := range c.since(0) {
		if m.Method == "<无法解析的行>" {
			t.Errorf("stderr 的内容不应出现在 stdout")
		}
	}
}

// 覆盖：需求 21.2（无法解析的输出行：按方法注入，或作为 Turn 的步骤）。
func TestBadOutputLines(t *testing.T) {
	w := MustWorld(&Scenario{
		Faults: []Fault{{Method: "session/list", RawLinesBefore: []string{"Loading...", "{broken"}, Times: 1}},
		Prompt: PromptSpec{Default: &TurnSpec{Steps: []Step{{Type: StepBadLine, Text: "<<garbage>>"}, {Type: StepMessage, Text: "好"}}}},
	})
	c := newClient(t, w)
	c.initialize()
	c.settle()
	_, during := c.mustCall("session/list", map[string]any{})
	if n := len(during); n != 2 || during[0].Method != "<无法解析的行>" || string(during[0].raw) != "Loading..." {
		t.Errorf("响应之前应有两行无法解析的输出：%v", kinds(during, false))
	}
	sid := c.newSession("/w", nil)
	_, during = c.mustCall("session/prompt", textPrompt(sid, "你好"))
	bad := 0
	for _, m := range during {
		if m.Method == "<无法解析的行>" {
			bad++
		}
	}
	if bad != 1 {
		t.Errorf("Turn 中应有一行无法解析的输出，实际 %d", bad)
	}
	if n := len(w.Log().filter(func(r Record) bool { return r.Kind == KindWriteRaw })); n != 3 {
		t.Errorf("原样行的记录 = %d 条", n)
	}
	// 客户端写入无法解析的行时，Fake 回复 -32700 并继续工作。
	mark := c.mark()
	if _, err := c.p.Stdin.Write([]byte("not json\n")); err != nil {
		t.Fatal(err)
	}
	c.waitUntil(callTimeout, "-32700 回复", func(inbox []tmsg, _ bool) bool {
		for _, m := range inbox[mark:] {
			if len(m.Error) > 0 && strings.Contains(string(m.Error), "-32700") {
				return true
			}
		}
		return false
	})
	if n := len(w.Log().filter(func(r Record) bool { return r.Kind == KindBadLine })); n != 1 {
		t.Errorf("收到的坏行记录 = %d 条", n)
	}
	if _, e, _ := c.call("session/list", map[string]any{}); e != nil {
		t.Errorf("坏行之后 Fake 应继续工作：%v", e.Message)
	}
}

// 覆盖：需求 21.2（进程意外退出：Turn 中途、按方法注入、启动后定时退出）。
func TestUnexpectedExit(t *testing.T) {
	t.Run("turnStep", func(t *testing.T) {
		w := MustWorld(&Scenario{Prompt: PromptSpec{Default: &TurnSpec{Steps: []Step{{Type: StepMessage, Text: "开始"}, {Type: StepExit, Code: 3}}}}})
		c := newClient(t, w)
		c.initialize()
		sid := c.newSession("/w", nil)
		mark := c.mark()
		c.send(map[string]any{"jsonrpc": "2.0", "id": 950, "method": "session/prompt", "params": textPrompt(sid, "你好")})
		c.waitUntil(callTimeout, "stdout 关闭", func(_ []tmsg, eof bool) bool { return eof })
		if err := c.p.Wait(); err == nil || err.(*ExitError).Code != 3 {
			t.Errorf("Wait = %v，期望退出码 3", err)
		}
		for _, m := range c.since(mark) {
			if m.isResponse() {
				t.Errorf("意外退出后不应有 prompt 响应")
			}
		}
		log := w.Log()
		if exits := log.Exits(); len(exits) != 1 || *exits[0].ExitCode != 3 {
			t.Errorf("退出记录 = %+v", exits)
		}
		if spans := log.Spans(sid); len(spans) != 1 || spans[0].Close.Note != "进程退出" {
			t.Errorf("退出后的关闭记录 = %+v", spans)
		}
		// 另一个实例加载这个会话时，回放末尾带合成收尾（Turn 没有结束）。
		c2 := newClient(t, w)
		c2.initialize()
		_, during := c2.load(sid, "/w", 0)
		replay := replayOnly(during)
		last := replay[len(replay)-1]
		if kiroField(updateRaw(last), "boundarySource") != "recovered" {
			t.Errorf("中途退出的 Turn 在回放中应以合成收尾结束：%s", last.kind())
		}
	})
	t.Run("fault", func(t *testing.T) {
		w := MustWorld(&Scenario{Faults: []Fault{{Method: "session/new", Exit: Int(7)}}})
		c := newClient(t, w)
		c.initialize()
		c.send(map[string]any{"jsonrpc": "2.0", "id": 951, "method": "session/new", "params": map[string]any{"cwd": "/w", "mcpServers": []any{}}})
		<-c.p.Done()
		if c.p.ExitCode() != 7 {
			t.Errorf("退出码 = %d", c.p.ExitCode())
		}
	})
	t.Run("afterMs", func(t *testing.T) {
		w := MustWorld(&Scenario{ExitAfterMs: 50})
		c := newClient(t, w)
		select {
		case <-c.p.Done():
		case <-time.After(callTimeout):
			t.Fatal("ExitAfterMs 没有生效")
		}
		if c.p.ExitCode() != 1 {
			t.Errorf("退出码 = %d", c.p.ExitCode())
		}
	})
}

// 覆盖：需求 21.2（超过 64 MiB 的单行：Turn 中的超长回复片段，以及按方法填充的响应）。
func TestHugeLine(t *testing.T) {
	if testing.Short() {
		t.Skip("短测试模式下跳过 64 MiB 单行")
	}
	const size = 64<<20 + 1024
	w := MustWorld(&Scenario{
		Quiet:  true,
		Prompt: PromptSpec{Default: &TurnSpec{NoLeadingConfigUpdate: true, Steps: []Step{{Type: StepHuge, Bytes: size}}}},
		// 填充响应的做法与超长片段相同，这里用 1 MiB 验证，避免测试占用过多内存。
		Faults: []Fault{{Method: "session/list", PadBytes: 1 << 20}},
	})
	p := w.Spawn("acp", "--agent-engine=v3")
	t.Cleanup(func() { _ = p.Kill() })
	br := bufio.NewReaderSize(p.Stdout, 1<<16)
	send := func(v any) {
		line, _ := json.Marshal(v)
		if _, err := p.Stdin.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	readUntilID := func(id string) (longest int, msg wireMsg) {
		for {
			line, err := br.ReadBytes('\n')
			if err != nil {
				t.Fatalf("读取失败：%v", err)
			}
			longest = max(longest, len(line))
			var m wireMsg
			if err := json.Unmarshal(line, &m); err != nil {
				t.Fatalf("超长行无法解析：%v", err)
			}
			if string(m.ID) == id && m.Method == "" {
				return longest, m
			}
		}
	}
	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}})
	readUntilID("1")
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/list", "params": map[string]any{}})
	if longest, m := readUntilID("2"); longest <= 1<<20 || !strings.Contains(string(m.Result), `"sessions"`) {
		t.Errorf("填充后的 session/list 响应行长 %d", longest)
	}
	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/new", "params": map[string]any{"cwd": "/w", "mcpServers": []any{}}})
	_, m := readUntilID("3")
	var r struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(m.Result, &r)
	send(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/prompt", "params": textPrompt(r.SessionID, "你好")})
	if longest, m := readUntilID("4"); longest <= 64<<20 || string(m.Result) != `{"stopReason":"end_turn"}` {
		t.Errorf("Turn 中最长的行 %d 字节，响应 %s", longest, m.Result)
	}
	for _, rec := range w.Log().NotificationsOut("session/update") {
		if len(rec.Params) > maxRecordedBody {
			t.Errorf("记录不应保存超长正文")
		}
	}
}

// 覆盖：需求 21.2（拒绝 --agent-engine=v3）；--version 的输出（插件据此取 actual_version）。
func TestArgs(t *testing.T) {
	w := MustWorld(&Scenario{RejectEngineV3: true, Version: "3.1.0"})
	p := w.Spawn("acp", "--agent-engine=v3")
	stderr, _ := readAllWithTimeout(p.Stderr, callTimeout)
	if err := p.Wait(); err == nil || err.(*ExitError).Code != 2 {
		t.Errorf("拒绝 V3 时 Wait = %v，期望退出码 2", err)
	}
	if !strings.Contains(stderr, "unexpected argument '--agent-engine' found") {
		t.Errorf("stderr = %q", stderr)
	}
	v := w.Spawn("--version")
	out, _ := readAllWithTimeout(v.Stdout, callTimeout)
	if out != "kiro-cli 3.1.0\n" || v.Wait() != nil {
		t.Errorf("--version 输出 %q", out)
	}
	d := MustWorld(nil).Spawn("--version")
	if out, _ := readAllWithTimeout(d.Stdout, callTimeout); out != "kiro-cli 3.7.0\n" {
		t.Errorf("默认 --version 输出 %q", out)
	}
	bad := MustWorld(nil).Spawn("chat")
	if err := bad.Wait(); err == nil || err.(*ExitError).Code != 2 {
		t.Errorf("未知子命令应以退出码 2 退出：%v", err)
	}
	starts := w.Log().Starts()
	if len(starts) != 2 || !equalStrings(starts[0].Args, []string{"acp", "--agent-engine=v3"}) {
		t.Errorf("启动记录 = %+v", starts)
	}
}

// 覆盖：需求 21.2（不公布 session/close、loadSession 与会话列表能力时，对应方法返回 -32601）。
func TestCapabilitiesNotAdvertised(t *testing.T) {
	w := MustWorld(&Scenario{Initialize: InitializeSpec{Close: Bool(false), LoadSession: Bool(false), List: Bool(false), Delete: Bool(false)}})
	c := newClient(t, w)
	res := c.initialize()
	var r struct {
		AgentCapabilities struct {
			LoadSession         bool                       `json:"loadSession"`
			SessionCapabilities map[string]json.RawMessage `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	_ = json.Unmarshal(res, &r)
	if r.AgentCapabilities.LoadSession || r.AgentCapabilities.SessionCapabilities["close"] != nil ||
		r.AgentCapabilities.SessionCapabilities["list"] != nil || r.AgentCapabilities.SessionCapabilities["delete"] != nil {
		t.Errorf("能力声明 = %s", res)
	}
	sid := c.newSession("/w", nil)
	for _, m := range []string{"session/close", "session/list", "session/delete"} {
		if _, e, _ := c.call(m, map[string]any{"sessionId": sid}); e == nil || e.Code != -32601 {
			t.Errorf("%s 未公布时应返回 -32601：%+v", m, e)
		}
	}
	if _, e, _ := c.call("session/load", map[string]any{"sessionId": sid, "cwd": "/w", "mcpServers": []any{}}); e == nil || e.Code != -32601 {
		t.Errorf("session/load 未公布时应返回 -32601：%+v", e)
	}
	if n := len(w.Log().Unadvertised()); n != 4 {
		t.Errorf("未公布方法的调用记录 = %d 条", n)
	}
	// 扩展方法列表可以整体替换。
	w2 := MustWorld(&Scenario{Initialize: InitializeSpec{ExtensionMethods: []string{}}})
	c2 := newClient(t, w2)
	if res := c2.initialize(); !strings.Contains(string(res), `"extensionMethods":[]`) {
		t.Errorf("空的 Extension_Method_List：%s", res)
	}
	if _, e, _ := c2.call("_kiro/session/history", map[string]any{"sessionId": "x"}); e == nil || e.Code != -32601 {
		t.Errorf("未公布 history 时应返回 -32601")
	}
}

// 覆盖：需求 21.2（initialize 不响应；也可延迟或返回错误）。
func TestInitializeFaults(t *testing.T) {
	w := MustWorld(&Scenario{Initialize: InitializeSpec{NoResponse: true}})
	c := newClient(t, w)
	mark := c.mark()
	c.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	time.Sleep(300 * time.Millisecond)
	for _, m := range c.since(mark) {
		t.Errorf("initialize 不响应时不应有任何输出：%s", m.kind())
	}
	c.mu.Lock()
	n := len(c.inbox)
	c.mu.Unlock()
	if n != 0 || c.p.Exited() {
		t.Errorf("initialize 不响应时进程应保持运行且没有输出")
	}

	w2 := MustWorld(&Scenario{Initialize: InitializeSpec{DelayMs: 150}})
	c2 := newClient(t, w2)
	start := time.Now()
	c2.initialize()
	if d := time.Since(start); d < 140*time.Millisecond {
		t.Errorf("initialize 应延迟约 150 ms，实际 %v", d)
	}

	w3 := MustWorld(&Scenario{Initialize: InitializeSpec{Error: &ErrorSpec{Preset: PresetInternal}}})
	c3 := newClient(t, w3)
	if _, e, _ := c3.call("initialize", map[string]any{"protocolVersion": 1}); e == nil || e.Code != -32603 {
		t.Errorf("initialize 应返回 -32603：%+v", e)
	}
}

// 覆盖：需求 21.2（Fake 发出客户端未实现的入站请求，记录客户端的 -32601 回复）。
func TestInboundUnknownRequest(t *testing.T) {
	w := MustWorld(&Scenario{InboundRequests: []InboundRequest{{Method: "fs/read_text_file", Params: json.RawMessage(`{"sessionId":"sess_x","path":"/w/a.txt"}`)}}})
	c := newClient(t, w)
	mark := c.mark()
	c.initialize()
	req := c.waitKind(mark, "REQ:fs/read_text_file")
	if string(req.ID) != "0" {
		t.Errorf("Fake 发出的第一个请求 ID 应为 0（与 ACP 官方 TypeScript 库一致）：%s", req.ID)
	}
	c.replyError(req.ID, -32601, "Method not found")
	log, err := waitLog(w, func(l *Log) bool { return len(l.RepliesIn("fs/read_text_file")) == 1 })
	if err != nil {
		t.Fatal("没有记录到客户端的回复")
	}
	reply := log.RepliesIn("fs/read_text_file")[0]
	out := log.RequestsOut("fs/read_text_file")[0]
	if !strings.Contains(string(reply.Error), "-32601") || reply.Time.Sub(out.Time) > time.Second || reply.SessionID != "sess_x" {
		t.Errorf("回复记录 = %+v", reply)
	}
}

// 覆盖：需求 21.2（stdin 关闭后不退出，只能被强制结束；用于验证孤儿防护的硬保证）。
func TestIgnoreStdinEOF(t *testing.T) {
	w := MustWorld(&Scenario{IgnoreStdinEOF: true})
	p := w.Spawn("acp", "--agent-engine=v3")
	_ = p.Stdin.Close()
	time.Sleep(150 * time.Millisecond)
	if p.Exited() {
		t.Fatal("IgnoreStdinEOF 时关闭 stdin 不应让进程退出")
	}
	_ = p.Kill()
	<-p.Done()

	normal := MustWorld(nil).Spawn("acp", "--agent-engine=v3")
	_ = normal.Stdin.Close()
	select {
	case <-normal.Done():
		if normal.ExitCode() != 0 {
			t.Errorf("关闭 stdin 后的退出码 = %d", normal.ExitCode())
		}
	case <-time.After(callTimeout):
		t.Fatal("关闭 stdin 后进程应退出")
	}
}

// 覆盖：需求 21.1（关闭 stdin 之前刚发出的请求照常处理：session/close 记为配对的关闭，而不是进程退出）。
func TestStdinCloseAfterRequests(t *testing.T) {
	w := MustWorld(nil)
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/w", nil)
	mark := c.mark()
	c.send(map[string]any{"jsonrpc": "2.0", "id": 70, "method": "session/close", "params": map[string]any{"sessionId": sid}})
	_ = c.p.Stdin.Close()
	inbox := c.waitUntil(callTimeout, "stdout 关闭", func(_ []tmsg, eof bool) bool { return eof })
	answered := false
	for _, m := range inbox[mark:] {
		answered = answered || (m.isResponse() && string(m.ID) == "70")
	}
	if !answered {
		t.Errorf("关闭 stdin 之前发出的 session/close 应得到响应")
	}
	if got := w.Log().UnpairedOpens(); len(got) != 0 {
		t.Errorf("session/close 应记为配对的关闭：%+v", got)
	}
	if c.p.ExitCode() != 0 {
		t.Errorf("退出码 = %d", c.p.ExitCode())
	}
}

// 覆盖：需求 21.2（按方法注入的错误与延迟：Match、Skip、Times 与 SessionID）。
func TestFaultRules(t *testing.T) {
	w := MustWorld(&Scenario{Faults: []Fault{
		{Method: "session/set_config_option", Match: map[string]json.RawMessage{"configId": json.RawMessage(`"autopilot"`)}, Skip: 1, Times: 1,
			Error: &ErrorSpec{Code: -32603, Message: "设置失败"}},
		{Method: "session/list", DelayMs: 120, Times: 1},
		{Method: "_kiro/session/history", Error: &ErrorSpec{Preset: PresetHeldElsewhere, Holder: "Kiro IDE", PID: 77}},
	}})
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/w", nil)
	set := func() *rpcError {
		_, e, _ := c.call("session/set_config_option", map[string]any{"sessionId": sid, "configId": "autopilot", "value": "off"})
		return e
	}
	if e := set(); e != nil {
		t.Errorf("Skip 1：第一次应成功：%v", e.Message)
	}
	if e := set(); e == nil || e.Message != "设置失败" {
		t.Errorf("第二次应返回注入的错误：%+v", e)
	}
	if e := set(); e != nil {
		t.Errorf("Times 1：第三次应成功：%v", e.Message)
	}
	if _, e, _ := c.call("session/set_config_option", map[string]any{"sessionId": sid, "configId": "model", "value": "auto"}); e != nil {
		t.Errorf("Match 不匹配的调用不受影响：%v", e.Message)
	}
	start := time.Now()
	c.mustCall("session/list", map[string]any{})
	if d := time.Since(start); d < 110*time.Millisecond {
		t.Errorf("session/list 应延迟约 120 ms，实际 %v", d)
	}
	_, e, _ := c.call("_kiro/session/history", map[string]any{"sessionId": sid, "beforeMessageId": "x"})
	if e == nil || e.Code != -32000 || !strings.Contains(e.Message, "Kiro IDE (pid 77)") {
		t.Errorf("注入的 SessionHeldElsewhereError = %+v", e)
	}
}

// 覆盖：需求 21.2（场景声明会话被其他客户端持有：加载成功，prompt 被拒；释放后可发 prompt）。
func TestStaticHolder(t *testing.T) {
	w := MustWorld(&Scenario{Sessions: []SessionSpec{{SessionID: "sess_held", Cwd: "/w", HeldBy: &HolderSpec{}}}})
	c := newClient(t, w)
	c.initialize()
	c.load("sess_held", "/w", 0)
	_, e, _ := c.call("session/prompt", textPrompt("sess_held", "你好"))
	if e == nil || !strings.Contains(e.Message, "Kiro IDE (pid 4242)") {
		t.Fatalf("默认持有方为 Kiro IDE：%+v", e)
	}
	w.ReleaseHold("sess_held")
	if _, e, _ := c.call("session/prompt", textPrompt("sess_held", "你好")); e != nil {
		t.Errorf("释放后应能发 prompt：%v", e.Message)
	}
	if err := w.HoldSession("sess_held", "Kiro CLI", 9); err != nil {
		t.Fatal(err)
	}
	if _, e, _ := c.call("session/prompt", textPrompt("sess_held", "你好")); e == nil || !strings.Contains(e.Message, "Kiro CLI (pid 9)") {
		t.Errorf("HoldSession 之后 prompt 应被拒绝：%+v", e)
	}
}

// 覆盖：需求 21.1（场景文件解析：拒绝未知字段与无效取值）。
func TestScenarioValidation(t *testing.T) {
	if _, err := ParseScenario([]byte(`{"unknownField": 1}`)); err == nil {
		t.Errorf("未知字段应被拒绝")
	}
	bad := []string{
		`{"sessions":[{"sessionId":"a"}]}`,
		`{"sessions":[{"sessionId":"a","cwd":"/w","mode":"nope"}]}`,
		`{"prompt":{"default":{"stopReason":"maybe"}}}`,
		`{"prompt":{"default":{"steps":[{"type":"dance"}]}}}`,
		`{"faults":[{"method":"session/list","error":{"preset":"oops"}}]}`,
		`{"auth":{"state":"sleepy"}}`,
		`{"sessions":[{"sessionId":"a","cwd":"/w","effortLevel":"high"}]}`,
		`{"prompt":{"default":{"steps":[{"type":"steer","text":"补充"}]}}}`,
		`{"prompt":{"rules":[{"turn":{"steps":[{"type":"steer","text":"补充"}]}}]}}`,
	}
	for _, s := range bad {
		if _, err := ParseScenario([]byte(s)); err == nil {
			t.Errorf("无效场景应被拒绝：%s", s)
		}
	}
	steered := `{"sessions":[{"sessionId":"a","cwd":"/w","turns":[{"steps":[{"type":"steer","text":"补充","windowEdge":true}]}],` +
		`"runningTurn":{"steps":[{"type":"steer","text":"再补充"}]}}]}`
	if _, err := ParseScenario([]byte(steered)); err != nil {
		t.Errorf("预置的历史 Turn 可以有 steer 步骤：%v", err)
	}
	sc, err := ParseScenario(nil)
	if err != nil || sc == nil {
		t.Fatalf("空场景应得到默认场景：%v", err)
	}
	round, err := ParseScenario(sc.JSON())
	if err != nil || round == nil {
		t.Errorf("场景应能编码后再解析：%v", err)
	}
}
