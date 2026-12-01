package adapter

// 本文件以进程内的 Fake_ACP_Agent 驱动真实的 Turn，检查 events.go 的映射（任务 19.1）。订阅推送（subscribe.go，任务 19.2）
// 实现之前，eventsTestRecord 替换 SessionManager 的钩子，按生产代码的顺序把实时更新、目录变化与终态交给 eventsForUpdate、
// eventsForCatalogChange 与 terminalEvent，记录构造出的事件；经真实钩子与订阅的检查见 TestEventsPublishToSubscribers。
// 测试辅助以 eventsTest 开头。

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// eventsTestEntry 是记录下的一个事件。
type eventsTestEntry struct {
	sessionID string // 产生它的钩子所属的会话
	ev        pluginbridge.PluginEvent
	terminal  bool
	rec       kiro.TurnRecord // terminal 为 true 时是终态记录
}

// eventsTestRecorder 记录 eventsTestRecord 构造出的事件，按钩子调用的顺序。
type eventsTestRecorder struct {
	mu      sync.Mutex
	entries []eventsTestEntry
}

// eventsTestRecord 替换 h.sm 的钩子（必须在任何会话加载之前调用），返回记录器。
func eventsTestRecord(h *harness) *eventsTestRecorder {
	r := &eventsTestRecorder{}
	add := func(e eventsTestEntry) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.entries = append(r.entries, e)
	}
	h.sm.SetHooks(kiro.SessionHooks{
		Update: func(u kiro.LiveUpdate) {
			for _, ev := range h.a.eventsForUpdate(u) {
				add(eventsTestEntry{sessionID: u.SessionID, ev: ev})
			}
		},
		TurnEnded: func(rec kiro.TurnRecord) {
			add(eventsTestEntry{sessionID: rec.SessionID, ev: h.a.terminalEvent(rec), terminal: true, rec: rec})
		},
		CatalogChanged: func(c kiro.CatalogChange) {
			add(eventsTestEntry{sessionID: c.SessionID, ev: h.a.eventsForCatalogChange(c)})
		},
	})
	return r
}

// all 返回截至此刻记录的事件。
func (r *eventsTestRecorder) all() []eventsTestEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.entries)
}

// run 返回 runID 的进度事件（payload.run_id 为 runID 的非终态事件）与终态事件。
func (r *eventsTestRecorder) run(runID string) (progress []pluginbridge.PluginEvent, terminals []pluginbridge.PluginEvent) {
	for _, e := range r.all() {
		switch {
		case e.terminal && e.rec.RunID == runID:
			terminals = append(terminals, e.ev)
		case !e.terminal && e.ev.Payload[payloadRunID] == runID:
			progress = append(progress, e.ev)
		}
	}
	return progress, terminals
}

// eventsTestTerminal 返回 runID 唯一的终态事件；不是恰好一个时测试失败。
func eventsTestTerminal(t *testing.T, r *eventsTestRecorder, runID string) pluginbridge.PluginEvent {
	t.Helper()
	_, terminals := r.run(runID)
	if len(terminals) != 1 {
		t.Fatalf("Turn %s 应恰好有 1 个终态事件，实际为 %d 个", runID, len(terminals))
	}
	return terminals[0]
}

const eventsTestSession = "sess_events-flow"

// 覆盖：需求 13.1、13.2、13.3、14.2、14.3（真实 Turn 的进度：run.started 在前、回复片段的 summary 为当前回复、工具调用的
// 步骤状态从 running 到 completed 或 failed；思考内容不进入任何事件的 summary 与 text；终态 summary 为最终回复）
func TestEventsFlowProgressAndThought(t *testing.T) {
	const thought = "这是不应外发的思考内容"
	sc := harnessSessionScenario(eventsTestSession)
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
		{Type: fakeacp.StepThought, Text: thought, Chunks: 3},
		{Type: fakeacp.StepMessage, Text: "第一段回复。", Chunks: 2},
		{Type: fakeacp.StepTool, Title: "列出工作目录", Kind: "execute", Output: "a.txt"},
		{Type: fakeacp.StepTool, Title: "运行会失败的命令", Fail: true},
		{Type: fakeacp.StepThought, Text: thought},
		{Type: fakeacp.StepMessage, Text: "第二段回复。"},
	}}
	h := harnessNew(t, sc)
	r := eventsTestRecord(h)
	rec := h.waitTurn(h.prompt(eventsTestSession, "请列出文件"))
	if rec.Status != kiro.TurnCompleted || rec.Reply != "第一段回复。第二段回复。" {
		t.Fatalf("Turn 应以 completed 结束且回复不含思考，实际为 %s：%q", rec.Status, rec.Reply)
	}

	for _, e := range r.all() {
		eventsTestCheckBase(t, e.ev, eventsTestSession)
		if strings.Contains(e.ev.Summary, thought) || strings.Contains(eventsTestWire(t, e.ev), thought) {
			t.Errorf("思考内容不应出现在任何事件中：%s %q", e.ev.Type, e.ev.Summary)
		}
	}
	progress, _ := r.run(rec.RunID)
	if len(progress) == 0 || progress[0].Type != eventRunStarted || progress[0].Status != statusRunning {
		t.Fatalf("Turn 的第一个进度事件应为 running 的 run.started：%+v", progress)
	}
	var replies []string
	steps := map[string][]string{}
	for _, ev := range progress[1:] {
		if ev.Type != eventSessionUpdated || ev.Status != statusRunning {
			t.Errorf("run.started 之后的进度事件应为 running 的 session.updated，实际为 %q、%q", ev.Type, ev.Status)
		}
		if tool, ok := ev.Payload[payloadTool].(map[string]any); ok {
			title := tool["title"].(string)
			steps[title] = append(steps[title], tool["status"].(string))
			if tool["tool_call_id"] == "" || tool["kind"] != "execute" {
				t.Errorf("工具步骤应带 toolCallId 与种类：%v", tool)
			}
			continue
		}
		replies = append(replies, ev.Summary)
	}
	if len(replies) == 0 || replies[len(replies)-1] != rec.Reply || !slices.Contains(replies, "第一段回复。") {
		t.Errorf("回复片段的 summary 应为截至此刻的回复：%q", replies)
	}
	for title, want := range map[string]string{"列出工作目录": statusCompleted, "运行会失败的命令": statusFailed} {
		got := steps[title]
		if len(got) < 2 || got[0] != statusRunning || got[len(got)-1] != want {
			t.Errorf("工具“%s”的步骤状态应从 running 到 %s，实际为 %v", title, want, got)
		}
	}

	term := eventsTestTerminal(t, r, rec.RunID)
	if term.Type != eventRunCompleted || term.Status != statusCompleted || term.Summary != rec.Reply {
		t.Errorf("终态应为 run.completed，summary 为最终回复，实际为 %q、%q、%q", term.Type, term.Status, term.Summary)
	}
	if term.Payload[payloadRunID] != rec.RunID || term.Payload[payloadStopReason] != kiro.StopReasonEndTurn {
		t.Errorf("终态 payload 应带 run_id 与 stop_reason：%v", term.Payload)
	}
	if all := r.all(); !all[len(all)-1].terminal {
		t.Errorf("终态事件应是 Turn 的最后一个事件")
	}
	if again := h.a.terminalEvent(rec); !reflect.DeepEqual(again, term) {
		t.Errorf("waitForRun 再取终态事件应与推送的相同：%+v 与 %+v", again, term)
	}
}

// 覆盖：需求 4.8、14.3、14.4、14.5、14.6、14.12（Fake 给出的每种结束信号：end_turn、cancelled、refusal、max_tokens、
// max_turn_requests、额度用尽、需要登录、其他 JSON-RPC 错误与进程意外退出）
func TestEventsFlowTerminalSignals(t *testing.T) {
	sc := harnessSessionScenario(eventsTestSession)
	rule := func(key string, turn fakeacp.TurnSpec) fakeacp.PromptRule {
		return fakeacp.PromptRule{TextContains: key, Turn: turn}
	}
	sc.Prompt.Rules = []fakeacp.PromptRule{
		rule("[cancelled]", fakeacp.TurnSpec{StopReason: kiro.StopReasonCancelled}),
		rule("[refusal]", fakeacp.TurnSpec{StopReason: kiro.StopReasonRefusal}),
		rule("[max_tokens]", fakeacp.TurnSpec{StopReason: kiro.StopReasonMaxTokens}),
		rule("[max_turn_requests]", fakeacp.TurnSpec{StopReason: kiro.StopReasonMaxTurnRequests}),
		rule("[usage]", fakeacp.TurnSpec{Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetUsageLimit}}),
		rule("[signin]", fakeacp.TurnSpec{Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetSignInRequired}}),
		rule("[internal]", fakeacp.TurnSpec{Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetInternal}}),
	}
	h := harnessNew(t, sc)
	r := eventsTestRecord(h)
	cases := []struct {
		key, typ, status, summary, errorKind string
	}{
		{"[end_turn]", eventRunCompleted, statusCompleted, "好的，已收到。", ""},
		{"[cancelled]", eventRunInterrupted, statusInterrupted, eventsSummaryInterrupted, ""},
		{"[refusal]", eventRunFailed, statusFailed, "", ""},
		{"[max_tokens]", eventRunFailed, statusFailed, "", ""},
		{"[max_turn_requests]", eventRunFailed, statusFailed, "", ""},
		{"[usage]", eventRunFailed, statusFailed, "Kiro 账户本月用量已达上限，请升级套餐或下月再试", string(kiro.ErrorKindUsageLimitReached)},
		{"[signin]", eventRunFailed, statusFailed, "需要登录 Kiro：请在终端运行 kiro-cli login 后重试", string(kiro.ErrorKindAuthRequired)},
		{"[internal]", eventRunFailed, statusFailed, "", string(kiro.ErrorKindOther)},
	}
	// 同一个装置依次运行各个 Turn（不用子测试：装置的辅助函数在失败时调用外层测试的 Fatalf）。
	seenReasons := map[string]string{}
	for _, c := range cases {
		rec := h.waitTurn(h.prompt(eventsTestSession, "结束信号 "+c.key))
		term := eventsTestTerminal(t, r, rec.RunID)
		if term.Type != c.typ || term.Status != c.status {
			t.Errorf("%s：终态 = %q、%q，应为 %q、%q（记录 %s，stopReason %q）", c.key, term.Type, term.Status, c.typ, c.status, rec.Status, rec.StopReason)
		}
		if c.summary != "" && term.Summary != c.summary {
			t.Errorf("%s：summary = %q，应为 %q", c.key, term.Summary, c.summary)
		}
		if c.status == statusFailed {
			if !eventsTestHasHan(term.Summary) || strings.Contains(term.Summary, "refusal") || strings.Contains(term.Summary, "max_t") {
				t.Errorf("%s：run.failed 的 summary 应为中文原因：%q", c.key, term.Summary)
			}
			if prev, dup := seenReasons[term.Summary]; dup {
				t.Errorf("%s 与 %s 的原因相同：%q", c.key, prev, term.Summary)
			}
			seenReasons[term.Summary] = c.key
		}
		if got, _ := term.Payload[payloadErrorKind].(string); got != c.errorKind {
			t.Errorf("%s：payload.error_kind = %q，应为 %q", c.key, got, c.errorKind)
		}
		eventsTestCheckBase(t, term, eventsTestSession)
		if term.Payload[payloadRunID] != rec.RunID || term.ID != rec.RunID+":"+c.status {
			t.Errorf("%s：终态应带 run_id，ID 为 <Run_ID>:<status>：%q、%v", c.key, term.ID, term.Payload[payloadRunID])
		}
	}
}

// 覆盖：需求 4.8（Kiro CLI 进程意外退出时，进行中的 Turn 以 failed 结束并给出终态事件）
func TestEventsFlowProcessExit(t *testing.T) {
	sc := harnessSessionScenario(eventsTestSession)
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
		{Type: fakeacp.StepMessage, Text: "回复到一半"},
		{Type: fakeacp.StepExit, Code: 1},
	}}
	h := harnessNew(t, sc)
	r := eventsTestRecord(h)
	rec := h.waitTurn(h.prompt(eventsTestSession, "会中途退出的任务"))
	if rec.Status != kiro.TurnFailed || !rec.ProcessExited {
		t.Fatalf("进程退出后 Turn 应以 failed 结束并标记 ProcessExited，实际为 %+v", rec)
	}
	term := eventsTestTerminal(t, r, rec.RunID)
	if term.Type != eventRunFailed || term.Status != statusFailed || term.Summary != "Kiro CLI 进程意外退出，任务已中断" {
		t.Errorf("进程意外退出应为 run.failed 并说明原因，实际为 %q、%q、%q", term.Type, term.Status, term.Summary)
	}
	if exited, _ := term.Payload[payloadProcessExited].(bool); !exited || term.Payload[payloadRunID] != rec.RunID {
		t.Errorf("终态 payload 应带 process_exited 与 run_id：%v", term.Payload)
	}
	eventsTestCheckBase(t, term, eventsTestSession)
}

// 覆盖：需求 11.7（事件中的图片附件只带 name、mime_type 与 kind=image，不含图片数据、URI 或本地路径）
func TestEventsFlowImageAttachments(t *testing.T) {
	h := harnessNew(t, harnessSessionScenario(eventsTestSession))
	r := eventsTestRecord(h)
	data := strings.Repeat("QUJD", 64)
	turn, err := h.sm.Prompt(h.reqCtx(), kiro.PromptParams{
		SessionID: eventsTestSession,
		Cwd:       h.cwdOf(eventsTestSession),
		Prompt:    []kiro.ContentBlock{kiro.TextBlock("看看这张图"), kiro.ImageBlock("image/png", data)},
	})
	if err != nil {
		t.Fatalf("发起带图片的 Turn 失败：%v", err)
	}
	rec := h.waitTurn(turn)
	progress, terminals := r.run(rec.RunID)
	if len(progress) == 0 || progress[0].Type != eventRunStarted || len(terminals) != 1 {
		t.Fatalf("应有 run.started 与 1 个终态事件：%d 个进度事件、%d 个终态事件", len(progress), len(terminals))
	}
	want := []map[string]any{{"name": "图片 1", "mime_type": "image/png", "kind": "image"}}
	for _, ev := range []pluginbridge.PluginEvent{progress[0], terminals[0]} {
		if got := ev.Payload[attachmentMetadataKey]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s 的 attachments = %v，应为 %v", ev.Type, got, want)
		}
	}
	for _, ev := range append(progress, terminals...) {
		wire := eventsTestWire(t, ev)
		for _, leaked := range []string{data, `"data"`, `"uri"`, "local_path"} {
			if strings.Contains(wire, leaked) {
				t.Errorf("%s 事件不应包含 %s：%s", ev.Type, leaked, wire)
			}
		}
	}
}

// 覆盖：需求 13.6（终态事件带 session_hint：title、cwd、last_activity_at）与设计 Hub 0.1.24 Integration Constraints
// （native_session 的 cwd 为会话的工作目录；会话记录没有缓存时不带 session_hint，以免清空 Hub 目录中的标题与 cwd）
func TestEventsFlowSessionHint(t *testing.T) {
	const titled, untitled = "sess_hint-titled", "sess_hint-new"
	sc := harnessSessionScenario(titled)
	sc.Sessions = append(sc.Sessions, fakeacp.SessionSpec{SessionID: untitled, Cwd: "/workspace/hint-new"}) // 没有标题：首条消息后由 Fake 生成
	h := harnessNew(t, sc)
	r := eventsTestRecord(h)

	if _, cached := h.a.cachedSession(titled); !cached {
		rec := h.waitTurn(h.prompt(titled, "没有缓存记录"))
		if term := eventsTestTerminal(t, r, rec.RunID); term.Payload[payloadSessionHint] != nil {
			t.Errorf("会话记录没有缓存时终态事件不应带 session_hint：%v", term.Payload[payloadSessionHint])
		}
	}

	before := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	h.a.rememberSession(kiro.SessionSummary{SessionID: titled, Cwd: h.cwdOf(titled), Title: "测试会话 1", UpdatedAt: before, Source: "local"})
	h.a.rememberSession(kiro.SessionSummary{SessionID: untitled, Cwd: "/workspace/hint-new", UpdatedAt: before, Source: "local"})
	if _, ok := h.a.cachedSession(untitled); !ok {
		t.Skip("依赖任务 18.1 的会话记录缓存（rememberSession 与 cachedSession）")
	}

	for _, c := range []struct {
		id, cwd, title string
	}{
		{titled, h.cwdOf(titled), "测试会话 1"},
		{untitled, "/workspace/hint-new", ""}, // 标题取 Turn 期间 focus_update 给出的标题
	} {
		rec := h.waitTurn(h.prompt(c.id, "生成会话标题的消息"))
		want := c.title
		if want == "" {
			info, _ := h.world.Session(c.id)
			want = info.Title
			if want == "" {
				t.Fatal("Fake 应在首条消息后为没有标题的会话生成标题")
			}
		}
		progress, terminals := r.run(rec.RunID)
		for _, ev := range append(progress, terminals...) {
			if cwd := eventsTestMap(t, "native_session", ev.Payload[payloadNativeSession])["cwd"]; cwd != c.cwd {
				t.Errorf("%s 事件的 native_session.cwd = %v，应为 %s", ev.Type, cwd, c.cwd)
			}
			if !strings.HasPrefix(ev.Type, "run.") || ev.Type == eventRunStarted {
				if ev.Payload[payloadSessionHint] != nil {
					t.Errorf("进度事件不应带 session_hint（Hub 会把目录条目的状态改为 idle）：%s", ev.Type)
				}
			}
		}
		term := eventsTestTerminal(t, r, rec.RunID)
		hint := eventsTestMap(t, "session_hint", term.Payload[payloadSessionHint])
		if hint["title"] != want || hint["cwd"] != c.cwd || hint["native_session_id"] != c.id {
			t.Errorf("session_hint 应带标题 %q 与 cwd %s，实际为 %v", want, c.cwd, hint)
		}
		at, err := time.Parse(time.RFC3339Nano, hint["last_activity_at"].(string))
		if err != nil || !at.Equal(rec.EndedAt) {
			t.Errorf("last_activity_at 应为 Turn 结束的时间 %v，实际为 %v（%v）", rec.EndedAt, hint["last_activity_at"], err)
		}
	}
}

// 覆盖：需求 13.11（session/load 返回后目录有变化时推送带 detail_snapshot 的事件；加载发生在 prompt 写出之前，没有已受理的
// 插件 Turn，事件为 idle 的 session.info，设计决定 D13）与设计 Hub 0.1.24 Integration Constraints（运行状态或当前选择变化的
// 事件带 detail_snapshot：目录变化、run.started 与终态事件带，其余进度事件不带）
func TestEventsFlowCatalogAndDetail(t *testing.T) {
	sc := harnessSessionScenario(eventsTestSession)
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
		{Type: fakeacp.StepMessage, Text: "回复", Chunks: 2},
		{Type: fakeacp.StepTool, Title: "列出文件"},
	}}
	h := harnessNew(t, sc)
	r := eventsTestRecord(h)
	rec := h.waitTurn(h.prompt(eventsTestSession, "你好"))

	var catalog []pluginbridge.PluginEvent
	for _, e := range r.all() {
		if e.ev.Summary == eventsSummaryCatalog {
			catalog = append(catalog, e.ev)
		}
	}
	if len(catalog) != 1 || catalog[0].Type != eventSessionInfo || catalog[0].Status != statusIdle || catalog[0].Payload[payloadRunID] != nil {
		t.Fatalf("首次加载得到目录后应推送 1 个 idle、不带 run_id 的 session.info：%+v", catalog)
	}
	eventsTestCheckBase(t, catalog[0], eventsTestSession)

	if h.a.detailSnapshot(eventsTestSession) == nil {
		t.Skip("依赖任务 26.1 的 detailSnapshot：骨架阶段返回 nil，事件省略 detail_snapshot")
	}
	progress, terminals := r.run(rec.RunID)
	if len(progress) < 2 || progress[0].Type != eventRunStarted {
		t.Fatalf("Turn 应有 run.started 与后续的进度事件：%+v", progress)
	}
	withDetail := append([]pluginbridge.PluginEvent{catalog[0], progress[0]}, terminals...)
	for _, ev := range withDetail {
		if eventsTestMap(t, ev.Type+" 的 detail_snapshot", ev.Payload[payloadDetailSnapshot]) == nil {
			t.Errorf("%s 应带 detail_snapshot", ev.Type)
		}
	}
	for _, ev := range progress[1:] {
		if _, ok := ev.Payload[payloadDetailSnapshot]; ok {
			t.Errorf("运行状态没有变化的进度事件不应带 detail_snapshot：%s %q", ev.Type, ev.Summary)
		}
	}
}

// 覆盖：需求 6.7（多个会话同时有 Active_Turn 时，每个事件只属于产生它的会话）
func TestEventsFlowSessionIsolation(t *testing.T) {
	const sa, sb = "sess_iso-a", "sess_iso-b"
	sc := harnessSessionScenario(sa, sb)
	sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{
		{Type: fakeacp.StepMessage, Text: "并发的回复内容", Chunks: 4, ChunkDelayMs: 5},
		{Type: fakeacp.StepTool, Title: "并发的工具"},
	}}
	h := harnessNew(t, sc)
	r := eventsTestRecord(h)
	ta, tb := h.prompt(sa, "甲"), h.prompt(sb, "乙")
	runs := map[string]string{sa: ta.RunID(), sb: tb.RunID()}
	h.waitTurn(ta)
	h.waitTurn(tb)
	counts := map[string]int{}
	for _, e := range r.all() {
		eventsTestCheckBase(t, e.ev, e.sessionID)
		if id, ok := e.ev.Payload[payloadRunID]; ok && id != runs[e.sessionID] {
			t.Errorf("会话 %s 的事件带了其他 Turn 的 run_id %v", e.sessionID, id)
		}
		if e.terminal {
			counts[e.sessionID]++
		}
	}
	if counts[sa] != 1 || counts[sb] != 1 {
		t.Errorf("每个会话应恰好有 1 个终态事件：%v", counts)
	}
}

// 覆盖：需求 13.1、13.10（经真实钩子与订阅：收到 running 的进度事件，以及恰好 1 个与 terminalEvent（waitForRun 的返回值）
// 相同的终态事件，每个事件都带本会话的 native_session）
func TestEventsPublishToSubscribers(t *testing.T) {
	h := harnessNew(t, harnessSessionScenario(eventsTestSession))
	ctx, cancel := context.WithCancel(h.ctx)
	t.Cleanup(cancel)
	ch, err := h.a.Subscribe(ctx, h.native(eventsTestSession))
	if harnessIsNotImplemented(err) {
		cancel()
		t.Skip("依赖任务 19.2 的订阅推送（adapter.subscribe 与 publishSessionEvent）")
	}
	if err != nil {
		t.Fatalf("Subscribe 失败：%v", err)
	}
	sub := harnessCollect(t, cancel, ch)
	rec := h.waitTurn(h.prompt(eventsTestSession, "订阅测试"))
	isTerminal := func(e pluginbridge.PluginEvent) bool {
		return strings.HasPrefix(e.Type, "run.") && e.Type != eventRunStarted
	}
	term := sub.waitFor("终态事件", isTerminal)
	sub.waitFor("running 的进度事件", func(e pluginbridge.PluginEvent) bool { return e.Status == statusRunning })
	if want := h.a.terminalEvent(rec); !reflect.DeepEqual(term, want) {
		t.Errorf("订阅收到的终态事件应与 waitForRun 的返回值相同：%+v 与 %+v", term, want)
	}
	time.Sleep(100 * time.Millisecond)
	n := 0
	for _, ev := range sub.snapshot() {
		eventsTestCheckBase(t, ev, eventsTestSession)
		if isTerminal(ev) {
			n++
		}
	}
	if n != 1 {
		t.Errorf("订阅应恰好收到 1 个终态事件，实际 %d 个", n)
	}
}
