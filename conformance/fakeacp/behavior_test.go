package fakeacp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// 本文件验证 Fake 各方法的行为：分页、会话占用与打开/关闭记录、历史游标、配置项、Stop_Reason、
// 中断、受理时机、加载尾随更新与只调用已公布方法。

// 覆盖：需求 21.1（session/list 分页、local 与 remote、各 agentMode 与 status）。
func TestListPaginationAndStatus(t *testing.T) {
	w := MustWorld(&Scenario{ListPageSize: 2, Sessions: []SessionSpec{
		{SessionID: "sess_a", Cwd: "/w/a", Title: "A", Mode: "vibe", Status: "idle", UpdatedAt: "2026-01-01T00:05:00Z"},
		{SessionID: "sess_b", Cwd: "/w/b", Title: "B", Mode: "spec", Status: "in_progress", UpdatedAt: "2026-01-01T00:04:00Z"},
		{SessionID: "sess_c", Cwd: "/w/c", Title: "C", Mode: "quick-spec", Status: "waiting_on_user", UpdatedAt: "2026-01-01T00:03:00Z"},
		{SessionID: "sess_d", Cwd: "/w/d", Title: "D", Status: "failed", Source: "remote", UpdatedAt: "2026-01-01T00:02:00Z"},
		{SessionID: "sess_e", Cwd: "/w/e", Title: "E", Status: "something_new", UpdatedAt: "2026-01-01T00:01:00Z"},
	}})
	c := newClient(t, w)
	c.initialize()
	type entry struct {
		SessionID string `json:"sessionId"`
		Meta      struct {
			Kiro struct {
				AgentMode string `json:"agentMode"`
				Source    string `json:"source"`
				Status    string `json:"status"`
			} `json:"kiro"`
		} `json:"_meta"`
	}
	var all []entry
	cursor := ""
	pages := 0
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		res, _ := c.mustCall("session/list", params)
		var page struct {
			Sessions   []entry `json:"sessions"`
			NextCursor string  `json:"nextCursor"`
		}
		_ = json.Unmarshal(res, &page)
		all = append(all, page.Sessions...)
		pages++
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if pages != 3 || len(all) != 5 {
		t.Fatalf("分页 %d 页、%d 个会话，期望 3 页、5 个", pages, len(all))
	}
	want := map[string][3]string{
		"sess_a": {"vibe", "local", "idle"}, "sess_b": {"spec", "local", "in_progress"},
		"sess_c": {"quick-spec", "local", "waiting_on_user"}, "sess_d": {"vibe", "remote", "failed"},
		"sess_e": {"vibe", "local", "something_new"},
	}
	for i, e := range all {
		if e.SessionID != []string{"sess_a", "sess_b", "sess_c", "sess_d", "sess_e"}[i] {
			t.Errorf("第 %d 个会话为 %s，应按 updatedAt 从新到旧", i, e.SessionID)
		}
		if got := [3]string{e.Meta.Kiro.AgentMode, e.Meta.Kiro.Source, e.Meta.Kiro.Status}; got != want[e.SessionID] {
			t.Errorf("%s 的 agentMode/source/status = %v，期望 %v", e.SessionID, got, want[e.SessionID])
		}
	}
	if _, e, _ := c.call("session/list", map[string]any{"cursor": "bogus"}); e == nil || e.Code != -32602 {
		t.Errorf("无效游标应返回 -32602：%+v", e)
	}
	if res, _ := c.mustCall("session/list", map[string]any{"cwd": "/w/c"}); !strings.Contains(string(res), "sess_c") || strings.Contains(string(res), "sess_a") {
		t.Errorf("带 cwd 时只应返回该目录的会话：%s", res)
	}
	if got := w.Log().Calls("session/list"); len(got) != 5 || got[0].Advertised == nil || !*got[0].Advertised {
		t.Errorf("session/list 的记录 = %d 条", len(got))
	}
}

// 覆盖：需求 21.1（status 只反映 Fake 自身：本实例运行 Turn 时为 in_progress，其他实例看到的仍是 idle）。
func TestListStatusReflectsOwnProcess(t *testing.T) {
	w := MustWorld(&Scenario{Prompt: PromptSpec{Default: &TurnSpec{Steps: []Step{{Type: StepGate, Name: "g"}}}}})
	p1 := newClient(t, w)
	p1.initialize()
	sid := p1.newSession("/workspace/project", nil)
	mark := p1.mark()
	p1.send(map[string]any{"jsonrpc": "2.0", "id": 900, "method": "session/prompt", "params": textPrompt(sid, "等一下")})
	p1.waitKind(mark, "session_info_update/turn_start")

	statusOf := func(c *tclient) string {
		res, _ := c.mustCall("session/list", map[string]any{})
		var r struct {
			Sessions []struct {
				Meta struct {
					Kiro struct {
						Status string `json:"status"`
					} `json:"kiro"`
				} `json:"_meta"`
			} `json:"sessions"`
		}
		_ = json.Unmarshal(res, &r)
		return r.Sessions[0].Meta.Kiro.Status
	}
	p2 := newClient(t, w)
	p2.initialize()
	if got := statusOf(p1); got != "in_progress" {
		t.Errorf("本实例 Turn 进行中时 status = %q", got)
	}
	if got := statusOf(p2); got != "idle" {
		t.Errorf("其他实例看到的 status = %q，应为 idle", got)
	}
	w.OpenGate("g")
	p1.waitUntil(callTimeout, "prompt 结束", func(inbox []tmsg, _ bool) bool {
		for _, m := range inbox[mark:] {
			if m.isResponse() && string(m.ID) == "900" {
				return true
			}
		}
		return false
	})
	if got := statusOf(p1); got != "idle" {
		t.Errorf("Turn 结束后 status = %q", got)
	}
}

// 覆盖：需求 21.1（会话占用：最先打开的实例持有，close 或退出后释放；记录 new、load 与 close 的配对）。
func TestLeaseAndOpenCloseRecords(t *testing.T) {
	w := MustWorld(nil)
	p1 := newClient(t, w)
	p1.initialize()
	sid := p1.newSession("/workspace/project", nil)
	p2 := newClient(t, w)
	p2.initialize()
	p2.load(sid, "/workspace/project", 50)

	if info, _ := w.Session(sid); info.HeldByProcess != p1.p.Name() || len(info.OpenIn) != 2 {
		t.Fatalf("占用持有方 = %q、打开于 %v", info.HeldByProcess, info.OpenIn)
	}
	if _, e, _ := p2.call("session/prompt", textPrompt(sid, "你好")); e == nil || !strings.Contains(e.Message, "prism-plugin-kiro") {
		t.Fatalf("p1 持有占用时 p2 的 prompt 应被拒绝：%+v", e)
	}
	p1.mustCall("session/close", map[string]any{"sessionId": sid})
	if _, e, _ := p2.call("session/prompt", textPrompt(sid, "你好")); e != nil {
		t.Fatalf("p1 关闭后 p2 应能发 prompt：%v", e.Message)
	}
	if info, _ := w.Session(sid); info.HeldByProcess != p2.p.Name() {
		t.Errorf("p2 发 prompt 后应取得占用，持有方 = %q", info.HeldByProcess)
	}
	if got := w.Log().OpenSessions(); len(got) != 1 || got[0] != sid {
		t.Errorf("此刻仍打开的会话 = %v", got)
	}
	p2.mustCall("session/close", map[string]any{"sessionId": sid})
	log := w.Log()
	if got := log.OpenSessions(); len(got) != 0 {
		t.Errorf("全部关闭后仍打开的会话 = %v", got)
	}
	if got := log.UnpairedOpens(); len(got) != 0 {
		t.Errorf("没有以 session/close 关闭的打开 = %+v", got)
	}
	spans := log.Spans(sid)
	if len(spans) != 2 || spans[0].Open.Method != "session/new" || spans[1].Open.Method != "session/load" {
		t.Errorf("打开记录 = %+v", spans)
	}
	if _, e, _ := p2.call("session/close", map[string]any{"sessionId": sid}); e == nil {
		t.Errorf("关闭未打开的会话应返回错误")
	}
	if got := w.OpenSessions(); len(got) != 0 {
		t.Errorf("World.OpenSessions = %v", got)
	}
}

// 覆盖：需求 21.2（进程意外退出：占用随进程释放，记录为进程退出导致的关闭）。
func TestKillReleasesLease(t *testing.T) {
	w := MustWorld(nil)
	p1 := newClient(t, w)
	p1.initialize()
	sid := p1.newSession("/workspace/project", nil)
	_ = p1.p.Kill()
	if err := p1.p.Wait(); err == nil {
		t.Fatal("被强制结束的进程 Wait 应返回错误")
	} else if ee, ok := err.(*ExitError); !ok || !ee.Killed {
		t.Fatalf("Wait 返回 %v", err)
	}
	if _, err := p1.p.Stdin.Write([]byte("{}\n")); err == nil {
		t.Errorf("进程退出后写 stdin 应失败")
	}
	spans := w.Log().Spans(sid)
	if len(spans) != 1 || !spans[0].Closed || spans[0].Close.Note != "进程退出" {
		t.Fatalf("进程退出后的关闭记录 = %+v", spans)
	}
	if got := w.Log().UnpairedOpens(); len(got) != 1 {
		t.Errorf("进程退出导致的关闭不算配对的 session/close：%+v", got)
	}
	p2 := newClient(t, w)
	p2.initialize()
	p2.load(sid, "/workspace/project", 0)
	if _, e, _ := p2.call("session/prompt", textPrompt(sid, "你好")); e != nil {
		t.Errorf("持有方退出后应能发 prompt：%v", e.Message)
	}
}

// 覆盖：需求 21.1（session/load 校验 cwd 与 mcpServers，并在状态中保留 sessionId）。
func TestLoadValidation(t *testing.T) {
	w := MustWorld(&Scenario{Sessions: []SessionSpec{{SessionID: "sess_x", Cwd: "/w/x"}}})
	c := newClient(t, w)
	c.initialize()
	cases := []map[string]any{
		{"sessionId": "sess_x", "cwd": "/w/other", "mcpServers": []any{}},
		{"sessionId": "sess_x", "cwd": "/w/x"},
		{"sessionId": "sess_missing", "cwd": "/w/x", "mcpServers": []any{}},
		{"sessionId": "sess_x", "cwd": "relative", "mcpServers": []any{}},
	}
	for i, params := range cases {
		if _, e, _ := c.call("session/load", params); e == nil || e.Code != -32602 {
			t.Errorf("第 %d 个无效的 session/load 应返回 -32602：%+v", i, e)
		}
	}
	if got := w.Log().OpenSessions(); len(got) != 0 {
		t.Errorf("失败的加载不应打开会话：%v", got)
	}
	if _, e, _ := c.call("session/new", map[string]any{"cwd": "", "mcpServers": []any{}}); e == nil {
		t.Errorf("cwd 为空的 session/new 应返回错误")
	}
}

// 覆盖：需求 21.1（_kiro/session/history 不带 beforeMessageId 时返回空且 hasMore 为 false；未知游标同样）。
func TestHistoryCursorRules(t *testing.T) {
	w := MustWorld(&Scenario{Sessions: []SessionSpec{{SessionID: "sess_h", Cwd: "/w/h", Turns: []TurnSpec{
		{User: &UserSpec{Text: "一"}, Steps: []Step{{Type: StepMessage, Text: "1"}}},
		{User: &UserSpec{Text: "二"}, Steps: []Step{{Type: StepMessage, Text: "2"}}},
		{User: &UserSpec{Text: "三"}, Steps: []Step{{Type: StepMessage, Text: "3"}}},
	}}}})
	c := newClient(t, w)
	c.initialize()
	for _, before := range []string{"", "no-such-message"} {
		params := map[string]any{"sessionId": "sess_h", "limit": 200}
		if before != "" {
			params["beforeMessageId"] = before
		}
		if res, _ := c.mustCall("_kiro/session/history", params); string(res) != `{"hasMore":false,"updates":[]}` {
			t.Errorf("游标 %q 的 history = %s", before, res)
		}
	}
	// 以 replayLimit 加载只拿到最后一个 Turn，再沿游标向前翻页，直到 hasMore 为 false。
	res, replay := c.load("sess_h", "/w/h", 3)
	var r struct {
		Meta struct {
			ReplayWindow *struct {
				HasMore               bool   `json:"hasMore"`
				OldestLoadedMessageID string `json:"oldestLoadedMessageId"`
			} `json:"replayWindow"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(res, &r)
	users := 0
	for _, m := range replayOnly(replay) {
		if m.kind() == "user_message_chunk" {
			users++
		}
	}
	if r.Meta.ReplayWindow == nil || !r.Meta.ReplayWindow.HasMore || users != 1 {
		t.Fatalf("replayLimit 3 应只回放最后一个 Turn 并给出 replayWindow：users=%d window=%+v", users, r.Meta.ReplayWindow)
	}
	cursor, pages, seen := r.Meta.ReplayWindow.OldestLoadedMessageID, 0, 0
	for {
		res, _ := c.mustCall("_kiro/session/history", map[string]any{"sessionId": "sess_h", "beforeMessageId": cursor, "limit": 3})
		var page struct {
			Updates []json.RawMessage `json:"updates"`
			HasMore bool              `json:"hasMore"`
			Oldest  string            `json:"oldestLoadedMessageId"`
		}
		_ = json.Unmarshal(res, &page)
		pages++
		for _, u := range page.Updates {
			if strings.Contains(string(u), `"user_message_chunk"`) {
				seen++
			}
		}
		if !page.HasMore {
			break
		}
		cursor = page.Oldest
		if pages > 10 {
			t.Fatal("翻页没有结束")
		}
	}
	if seen != 2 {
		t.Errorf("向前翻页应读到前两个 Turn 的用户消息，实际 %d 条（%d 页）", seen, pages)
	}
}

// 覆盖：需求 21.1（session/set_config_option 的 autopilot、model 与 effortLevel；取值校验）。
func TestSetConfigOption(t *testing.T) {
	w := MustWorld(&Scenario{Catalog: CatalogSpec{EffortLevel: true}})
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/workspace/project", nil)
	currents := func(res json.RawMessage) map[string]string {
		var r struct {
			ConfigOptions []struct {
				ID           string `json:"id"`
				CurrentValue string `json:"currentValue"`
			} `json:"configOptions"`
		}
		_ = json.Unmarshal(res, &r)
		out := map[string]string{}
		for _, o := range r.ConfigOptions {
			out[o.ID] = o.CurrentValue
		}
		return out
	}
	set := func(id, value string) (map[string]string, *rpcError) {
		res, e, _ := c.call("session/set_config_option", map[string]any{"sessionId": sid, "configId": id, "value": value})
		return currents(res), e
	}
	if _, e := set("effortLevel", "high"); e == nil {
		t.Errorf("默认模型 auto 没有推理强度，设置 effortLevel 应失败")
	}
	got, e := set("model", "claude-sonnet-4.5")
	if e != nil || got["effortLevel"] != "medium" {
		t.Fatalf("切到支持推理强度的模型后应出现 effortLevel（默认 medium）：%v %v", got, e)
	}
	if got, _ = set("effortLevel", "high"); got["effortLevel"] != "high" {
		t.Errorf("effortLevel = %q", got["effortLevel"])
	}
	if got, _ = set("autopilot", "off"); got["autopilot"] != "off" {
		t.Errorf("autopilot = %q", got["autopilot"])
	}
	if got, _ = set("model", "auto"); got["effortLevel"] != "" {
		t.Errorf("切回不支持推理强度的模型后 effortLevel 配置项应消失：%v", got)
	}
	for _, bad := range [][2]string{{"autopilot", "maybe"}, {"nope", "x"}, {"model", "gpt-9"}} {
		if _, e := set(bad[0], bad[1]); e == nil || e.Code != -32602 {
			t.Errorf("set_config_option(%s=%s) 应返回 -32602：%+v", bad[0], bad[1], e)
		}
	}
	if info, _ := w.Session(sid); info.Autopilot != "off" || info.Model != "auto" {
		t.Errorf("会话状态 = %+v", info)
	}
	// 不公布 autopilot 时没有该配置项。
	w2 := MustWorld(&Scenario{Catalog: CatalogSpec{NoAutopilot: true, DefaultAutopilot: "off"}})
	c2 := newClient(t, w2)
	c2.initialize()
	res, _ := c2.mustCall("session/new", map[string]any{"cwd": "/w", "mcpServers": []any{}})
	if _, ok := currents(res)["autopilot"]; ok {
		t.Errorf("NoAutopilot 时不应公布 autopilot")
	}
}

// 覆盖：需求 21.1（session/set_mode 默认只推送 config_option_update；场景可另外推送 current_mode_update）。
func TestSetModeUpdates(t *testing.T) {
	for _, withCurrent := range []bool{false, true} {
		w := MustWorld(&Scenario{Catalog: CatalogSpec{CurrentModeUpdate: withCurrent}})
		c := newClient(t, w)
		c.initialize()
		sid := c.newSession("/workspace/project", nil)
		c.settle()
		_, during := c.mustCall("session/set_mode", map[string]any{"sessionId": sid, "modeId": "spec"})
		has := false
		for _, k := range kinds(during, true) {
			has = has || k == "current_mode_update"
		}
		if has != withCurrent {
			t.Errorf("CurrentModeUpdate=%v 时是否推送 current_mode_update = %v", withCurrent, has)
		}
		if _, e, _ := c.call("session/set_mode", map[string]any{"sessionId": sid, "modeId": "nope"}); e == nil {
			t.Errorf("未知模式应返回错误")
		}
		res, _ := c.mustCall("session/list", map[string]any{})
		if !strings.Contains(string(res), `"agentMode":"spec"`) {
			t.Errorf("切换模式后 session/list 的 agentMode 应随之变化：%s", res)
		}
	}
}

// 覆盖：需求 21.1（session/prompt 的每种 Stop_Reason）。
func TestPromptStopReasons(t *testing.T) {
	reasons := []string{"end_turn", "refusal", "max_tokens", "max_turn_requests", "cancelled"}
	var queue []TurnSpec
	for _, r := range reasons {
		queue = append(queue, TurnSpec{StopReason: r, Steps: []Step{{Type: StepMessage, Text: "x"}}})
	}
	w := MustWorld(&Scenario{Prompt: PromptSpec{Queue: queue}})
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/workspace/project", nil)
	for _, want := range reasons {
		res, _ := c.mustCall("session/prompt", textPrompt(sid, "你好"))
		if string(res) != `{"stopReason":"`+want+`"}` {
			t.Errorf("响应 = %s，期望 stopReason %s", res, want)
		}
	}
	if info, _ := w.Session(sid); info.Turns != len(reasons) || info.Running {
		t.Errorf("Turn 数 = %d、进行中 = %v", info.Turns, info.Running)
	}
}

// 覆盖：需求 21.1（session/prompt 校验：内容字段名为 prompt、图片需要能力、同一会话至多一个进行中的 prompt）。
func TestPromptValidation(t *testing.T) {
	w := MustWorld(&Scenario{Prompt: PromptSpec{Default: &TurnSpec{Steps: []Step{{Type: StepGate, Name: "hold"}}}}})
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/workspace/project", nil)
	bad := []map[string]any{
		{"sessionId": sid, "content": []any{map[string]any{"type": "text", "text": "x"}}},
		{"sessionId": sid, "prompt": []any{}},
		{"sessionId": sid, "prompt": []any{map[string]any{"type": "image", "mimeType": "image/png", "data": "不是 base64"}}},
		{"sessionId": sid, "prompt": []any{map[string]any{"type": "audio", "data": "AAAA"}}},
		{"sessionId": "sess_unknown", "prompt": []any{map[string]any{"type": "text", "text": "x"}}},
	}
	for i, params := range bad {
		if _, e, _ := c.call("session/prompt", params); e == nil || e.Code != -32602 {
			t.Errorf("第 %d 个无效的 prompt 应返回 -32602：%+v", i, e)
		}
	}
	other := c.newSession("/workspace/project", nil)
	c.mustCall("session/close", map[string]any{"sessionId": other})
	if _, e, _ := c.call("session/prompt", textPrompt(other, "x")); e == nil {
		t.Errorf("对未打开的会话发 prompt 应返回错误")
	}
	mark := c.mark()
	c.send(map[string]any{"jsonrpc": "2.0", "id": 901, "method": "session/prompt", "params": textPrompt(sid, "第一条")})
	c.waitKind(mark, "session_info_update/turn_start")
	if _, e, _ := c.call("session/prompt", textPrompt(sid, "第二条")); e == nil {
		t.Errorf("同一会话已有进行中的 prompt 时应拒绝第二个")
	}
	w.OpenGate("hold")
}

// 覆盖：需求 21.1（session/cancel：Turn 以 cancelled 结束；收到取消后的延迟可控）。
func TestCancelEndsTurn(t *testing.T) {
	w := MustWorld(&Scenario{Prompt: PromptSpec{Default: &TurnSpec{
		CancelDelayMs: 80,
		Steps:         []Step{{Type: StepMessage, Text: "开始"}, {Type: StepWait, Ms: 60000}},
	}}})
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/workspace/project", nil)
	mark := c.mark()
	c.send(map[string]any{"jsonrpc": "2.0", "id": 902, "method": "session/prompt", "params": textPrompt(sid, "数到 200")})
	c.waitKind(mark, "agent_message_chunk")
	start := time.Now()
	c.notify("session/cancel", map[string]any{"sessionId": sid})
	var resp tmsg
	inbox := c.waitUntil(callTimeout, "cancelled 响应", func(inbox []tmsg, _ bool) bool {
		for _, m := range inbox[mark:] {
			if m.isResponse() && string(m.ID) == "902" {
				resp = m
				return true
			}
		}
		return false
	})
	if string(resp.Result) != `{"stopReason":"cancelled"}` {
		t.Fatalf("取消后的响应 = %s", resp.Result)
	}
	if d := time.Since(start); d < 70*time.Millisecond {
		t.Errorf("CancelDelayMs 为 80 时响应过早：%v", d)
	}
	got := collapse(normalizeKinds(kinds(inbox[mark:resp.seq], true)))
	tail := got[len(got)-5:]
	// 与 session_prompt_cancelled.json 一致：turn_completion（aborted）→ session_usage → turn_end → focus_update → context_usage。
	if !equalStrings(tail, []string{"turn_completion", "session_usage", "turn_end", "focus_update", "context_usage"}) {
		t.Errorf("取消的 Turn 的收尾 = %v", got)
	}
	// 会话没有进行中的 Turn 时取消被忽略。
	c.notify("session/cancel", map[string]any{"sessionId": sid})
	if _, err := waitLog(w, func(l *Log) bool { return len(l.NotificationsIn("session/cancel")) == 2 }); err != nil {
		t.Errorf("session/cancel 通知的记录不足 2 条")
	}
}

// waitLog 等待记录满足 cond（最多 callTimeout）。
func waitLog(w *World, cond func(*Log) bool) (*Log, error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	return w.WaitLog(ctx, cond)
}

// 覆盖：需求 21.1（审批：中断时客户端以 cancelled 回复，Turn 以 cancelled 结束；拒绝时工具失败、Turn 继续）。
func TestApprovalCancelAndReject(t *testing.T) {
	steps := []Step{{Type: StepTool, Command: "rm -rf build"}, {Type: StepMessage, Text: "完成"}}
	w := MustWorld(&Scenario{Catalog: CatalogSpec{DefaultAutopilot: "off"}, Prompt: PromptSpec{Default: &TurnSpec{Steps: steps}}})
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/workspace/project", nil)

	// 拒绝：工具以 failed（denied）结束，Turn 照常 end_turn。
	c.setPermission(func(json.RawMessage) any {
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "reject"}}
	})
	res, during := c.mustCall("session/prompt", textPrompt(sid, "清理"))
	if string(res) != `{"stopReason":"end_turn"}` {
		t.Errorf("拒绝审批后的响应 = %s", res)
	}
	denied := false
	for _, m := range during {
		if m.kind() == "tool_call_update" && strings.Contains(string(m.Params), `"denied"`) {
			denied = true
		}
	}
	if !denied {
		t.Errorf("拒绝后应推送 failureReason 为 denied 的 tool_call_update")
	}

	// 中断：先以 cancelled 回复审批，再发 session/cancel。
	c.setPermission(nil)
	mark := c.mark()
	c.send(map[string]any{"jsonrpc": "2.0", "id": 903, "method": "session/prompt", "params": textPrompt(sid, "清理")})
	req := c.waitKind(mark, "REQ:session/request_permission")
	c.reply(req.ID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
	c.notify("session/cancel", map[string]any{"sessionId": sid})
	var resp tmsg
	c.waitUntil(callTimeout, "cancelled 响应", func(inbox []tmsg, _ bool) bool {
		for _, m := range inbox[mark:] {
			if m.isResponse() && string(m.ID) == "903" {
				resp = m
				return true
			}
		}
		return false
	})
	if string(resp.Result) != `{"stopReason":"cancelled"}` {
		t.Errorf("中断后的响应 = %s", resp.Result)
	}
	replies := w.Log().PermissionReplies()
	if len(replies) != 2 || !strings.Contains(string(replies[1].Result), `"cancelled"`) || replies[1].Note != "" {
		t.Errorf("审批回复记录 = %+v", replies)
	}
	// 重复回复同一个审批会被记为重复。
	c.reply(req.ID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
	log, err := waitLog(w, func(l *Log) bool { return len(l.PermissionReplies()) == 3 })
	if err != nil || log.PermissionReplies()[2].Note != "重复回复" {
		t.Errorf("重复回复的记录 = %+v", log.PermissionReplies())
	}
}

// 覆盖：需求 21.1（可控的受理时机：AckDelayMs 推迟 user_message_id_assigned；ack 为 none 时不发受理信号）。
func TestAckTiming(t *testing.T) {
	w := MustWorld(&Scenario{Prompt: PromptSpec{Queue: []TurnSpec{
		{AckDelayMs: 150, Steps: []Step{{Type: StepMessage, Text: "好"}}},
		{Ack: AckNone, NoLeadingConfigUpdate: true, ResponseDelayMs: 50},
		{Ack: AckTurnStart, NoLeadingConfigUpdate: true},
	}}})
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/workspace/project", nil)
	c.settle()

	mark := c.mark()
	start := time.Now()
	c.send(map[string]any{"jsonrpc": "2.0", "id": 904, "method": "session/prompt", "params": textPrompt(sid, "一")})
	first := c.waitKind(mark, "config_option_update")
	firstAt := time.Since(start)
	c.waitKind(first.seq, "session_info_update/user_message_id_assigned")
	if d := time.Since(start); d < 140*time.Millisecond || firstAt > 100*time.Millisecond {
		t.Errorf("config_option_update 在 %v 到达、受理信号在 %v 到达；期望前者立即、后者约 150 ms", firstAt, d)
	}
	c.waitUntil(callTimeout, "第一个 prompt 结束", func(inbox []tmsg, _ bool) bool {
		for _, m := range inbox[mark:] {
			if m.isResponse() && string(m.ID) == "904" {
				return true
			}
		}
		return false
	})

	_, during := c.mustCall("session/prompt", textPrompt(sid, "二"))
	for _, k := range kinds(during, true) {
		if k == "session_info_update/user_message_id_assigned" || k == "session_info_update/turn_start" || k == "agent_message_chunk" {
			t.Errorf("ack 为 none 时不应有受理信号：%s", k)
		}
	}
	_, during = c.mustCall("session/prompt", textPrompt(sid, "三"))
	ks := kinds(during, true)
	if len(ks) == 0 || contains(ks, "session_info_update/user_message_id_assigned") || !contains(ks, "session_info_update/turn_start") {
		t.Errorf("ack 为 turn_start 时的更新 = %v", ks)
	}
}

// 覆盖：需求 21.1（session/load 响应之后尾随的 context_usage 与 available_commands_update，以及在途的回放更新）。
func TestLoadTrailingAndDeferredReplay(t *testing.T) {
	w := MustWorld(&Scenario{
		Load: LoadSpec{TrailingDelayMs: 120, TrailingRepeat: 2, ReplayAfterResponse: 2},
		Sessions: []SessionSpec{{SessionID: "sess_t", Cwd: "/w/t", Turns: []TurnSpec{
			{User: &UserSpec{Text: "一"}, Steps: []Step{{Type: StepMessage, Text: "1"}}},
		}}},
	})
	c := newClient(t, w)
	c.initialize()
	start := time.Now()
	_, during := c.load("sess_t", "/w/t", 0)
	after := c.afterLastResponse("available_commands_update")
	if d := time.Since(start); d < 110*time.Millisecond {
		t.Errorf("尾随更新应在响应约 120 ms 后到达，实际 %v", d)
	}
	if len(replayOnly(after)) != 2 {
		t.Errorf("响应之后应有 2 条在途的回放更新：%v", kinds(after, true))
	}
	if n := len(replayOnly(during)); n != 5 {
		t.Errorf("响应之前的回放更新 = %d 条，期望 5 条（共 7 条，推迟 2 条）", n)
	}
	more := c.waitUntil(callTimeout, "第二组尾随更新", func(inbox []tmsg, _ bool) bool {
		n := 0
		for _, m := range inbox {
			if m.kind() == "available_commands_update" {
				n++
			}
		}
		return n >= 2
	})
	_ = more
	w2 := MustWorld(&Scenario{Load: LoadSpec{NoTrailing: true}, Sessions: []SessionSpec{{SessionID: "sess_t", Cwd: "/w/t"}}})
	c2 := newClient(t, w2)
	c2.initialize()
	c2.load("sess_t", "/w/t", 0)
	c2.settle()
	for _, m := range c2.since(0) {
		if m.kind() == "available_commands_update" {
			t.Errorf("NoTrailing 时不应有尾随更新")
		}
	}
}

// 覆盖：需求 21.1（只调用已公布方法：未公布的方法返回 -32601 并在记录中标出；_session/steer 只在场景公布时可用）。
func TestAdvertisedMethodsAndSteer(t *testing.T) {
	w := MustWorld(nil)
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/workspace/project", nil)
	if _, e, _ := c.call("_session/steer", map[string]any{"sessionId": sid, "message": "补充"}); e == nil || e.Code != -32601 {
		t.Errorf("未公布 steer 时应返回 -32601：%+v", e)
	}
	if _, e, _ := c.call("_kiro/memory/list", map[string]any{}); e == nil || e.Code != -32601 {
		t.Errorf("已公布但 Fake 未实现的方法应返回 -32601：%+v", e)
	}
	un := w.Log().Unadvertised()
	if len(un) != 1 || un[0].Method != "_session/steer" {
		t.Errorf("未公布方法的调用记录 = %+v", un)
	}
	if got := w.Log().Methods(); !equalStrings(got[:2], []string{"initialize", "session/new"}) {
		t.Errorf("调用顺序 = %v", got)
	}

	w2 := MustWorld(&Scenario{Initialize: InitializeSpec{Steer: true}, Prompt: PromptSpec{Default: &TurnSpec{Steps: []Step{{Type: StepGate, Name: "g"}}}}})
	c2 := newClient(t, w2)
	res := c2.initialize()
	if !strings.Contains(string(res), `"_session/steer"`) {
		t.Fatalf("Steer 为 true 时应公布 _session/steer")
	}
	sid2 := c2.newSession("/workspace/project", nil)
	if res, _ := c2.mustCall("_session/steer", map[string]any{"sessionId": sid2, "message": "补充"}); !strings.Contains(string(res), `"queued":false`) {
		t.Errorf("没有进行中的 Turn 时 steer = %s", res)
	}
	mark := c2.mark()
	c2.send(map[string]any{"jsonrpc": "2.0", "id": 905, "method": "session/prompt", "params": textPrompt(sid2, "开始")})
	c2.waitKind(mark, "session_info_update/turn_start")
	if res, _ := c2.mustCall("_session/steer", map[string]any{"sessionId": sid2, "message": "补充"}); string(res) != `{"queued":true}` {
		t.Errorf("Turn 进行中 steer = %s", res)
	}
	w2.OpenGate("g")
	if len(w2.Log().Unadvertised()) != 0 {
		t.Errorf("公布后调用 steer 不应记为未公布")
	}
}

// 覆盖：需求 21.1（_kiro/session/rename 不需要加载会话；只有加载了会话的实例收到变更通知）。
func TestRenameWithoutLoad(t *testing.T) {
	w := MustWorld(&Scenario{Sessions: []SessionSpec{{SessionID: "sess_r", Cwd: "/w/r", Title: "旧"}}})
	c := newClient(t, w)
	c.initialize()
	c.settle()
	res, during := c.mustCall("_kiro/session/rename", map[string]any{"sessionId": "sess_r", "title": "新"})
	if string(res) != `{"success":true}` || len(during) != 0 {
		t.Errorf("未加载时重命名 = %s，通知 %v", res, kinds(during, false))
	}
	if info, _ := w.Session("sess_r"); info.Title != "新" || len(info.OpenIn) != 0 {
		t.Errorf("重命名后 = %+v", info)
	}
	if _, e, _ := c.call("_kiro/session/rename", map[string]any{"sessionId": "sess_r", "title": ""}); e == nil {
		t.Errorf("空标题应返回错误")
	}
	if _, e, _ := c.call("_kiro/session/rename", map[string]any{"sessionId": "sess_none", "title": "x"}); e == nil {
		t.Errorf("不存在的会话应返回错误")
	}
}

// 覆盖：需求 21.1（会话删除后不再列出、不能加载；删除打开着的会话记为关闭）。
func TestDeleteLoadedSession(t *testing.T) {
	w := MustWorld(nil)
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/workspace/project", nil)
	c.mustCall("session/delete", map[string]any{"sessionId": sid})
	if _, e, _ := c.call("session/load", map[string]any{"sessionId": sid, "cwd": "/workspace/project", "mcpServers": []any{}}); e == nil {
		t.Errorf("加载已删除的会话应返回错误")
	}
	spans := w.Log().Spans(sid)
	if len(spans) != 1 || !spans[0].Closed || spans[0].Close.Method != "session/delete" {
		t.Errorf("删除打开着的会话的记录 = %+v", spans)
	}
	if info, _ := w.Session(sid); !info.Deleted {
		t.Errorf("会话应标记为已删除")
	}
}

// 覆盖：需求 21.1（Rules 按 prompt 文本选择脚本，Queue 依次取用，最后用 Default）。
func TestPromptScriptSelection(t *testing.T) {
	w := MustWorld(&Scenario{Prompt: PromptSpec{
		Rules:   []PromptRule{{TextContains: "拒绝", Times: 1, Turn: TurnSpec{StopReason: "refusal"}}},
		Queue:   []TurnSpec{{StopReason: "max_tokens"}},
		Default: &TurnSpec{StopReason: "end_turn"},
	}})
	c := newClient(t, w)
	c.initialize()
	sid := c.newSession("/workspace/project", nil)
	for _, tc := range [][2]string{{"请拒绝", "refusal"}, {"请拒绝", "max_tokens"}, {"普通", "end_turn"}} {
		res, _ := c.mustCall("session/prompt", textPrompt(sid, tc[0]))
		if !strings.Contains(string(res), tc[1]) {
			t.Errorf("prompt %q 的响应 = %s，期望 %s", tc[0], res, tc[1])
		}
	}
	if info, _ := w.Session(sid); len(info.UserMessages) != 3 || info.UserMessages[0] != "请拒绝" {
		t.Errorf("正文中的用户消息 = %v", info.UserMessages)
	}
}
