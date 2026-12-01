package adapter

// 本文件测试 adapter.readHistoryStream 的初始读取（任务 25.1；需求 9.7、11.7、17.1–17.4、17.6–17.11）：以进程内的
// Fake_ACP_Agent 为后端，断言推送的 turn 事件与结束事件，以及 Fake 记录的加载、翻页与关闭。测试辅助以 historyTest 开头。

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	// historyTestS1 是一致性场景中有 21 个历史 Turn 的会话：每个 Turn 有思考、4 个工具与一段回复，第 21 轮带图片且第 4 个
	// 工具失败；replayLimit 为 200 时必须向前翻页才能读满 20 个 Turn。
	historyTestS1      = "sess_c0f00001-0000-4000-8000-000000000001"
	historyTestS1Turns = 21
	// historyTestPNG 是场景中图片 base64 数据的开头，输出中不应出现。
	historyTestPNG = "iVBORw0KGgo"
	// historyTestStreamID 是测试使用的流 ID。
	historyTestStreamID = "history-test"
)

// historyTestRead 读取一次历史（Live 为 false），等流结束、channel 关闭后返回全部事件。
func historyTestRead(t *testing.T, h *harness, sessionID string, limit int) []pluginbridge.HistoryStreamEvent {
	t.Helper()
	hs := h.readHistory(h.native(sessionID), pluginbridge.HistoryStreamRequest{StreamID: historyTestStreamID, Limit: limit})
	hs.waitFor("历史流结束", harnessHistoryDone)
	hs.waitClosed("历史流结束后 channel 关闭")
	return hs.snapshot()
}

// historyTestTurns 返回初始读取推送的 Turn（按推送顺序）：最后一个事件必须是 end，之前都是 source 为 initial、operation
// 为 append、Revision 为 1 的 turn 事件。
func historyTestTurns(t *testing.T, events []pluginbridge.HistoryStreamEvent) []pluginbridge.HistoryTurn {
	t.Helper()
	if len(events) == 0 || events[len(events)-1].Type != historyEventEnd {
		t.Fatalf("历史流应以 end 结束（需求 17.2），实际事件：%s", historyTestDescribe(events))
	}
	var turns []pluginbridge.HistoryTurn
	for _, ev := range events[:len(events)-1] {
		if ev.Type != historyEventTurn || ev.Turn == nil {
			t.Fatalf("end 之前只应有 turn 事件，实际事件：%s", historyTestDescribe(events))
		}
		if ev.Source != historySourceInitial || ev.Operation != historyOpAppend || ev.Turn.Revision != 1 {
			t.Errorf("初始读取的 turn 事件应为 initial、append、Revision 1（需求 17.1），实际为 %s/%s/%d",
				ev.Source, ev.Operation, ev.Turn.Revision)
		}
		turns = append(turns, *ev.Turn)
	}
	return turns
}

// historyTestDescribe 简要描述事件序列（类型、来源、操作、TurnID 与 Revision），用于失败信息。
func historyTestDescribe(events []pluginbridge.HistoryStreamEvent) string {
	parts := make([]string, 0, len(events))
	for _, ev := range events {
		s := ev.Type
		if ev.Turn != nil {
			s += fmt.Sprintf("(%s/%s %s r%d)", ev.Source, ev.Operation, ev.Turn.TurnID, ev.Turn.Revision)
		}
		if ev.Error != "" {
			s += fmt.Sprintf("(%q retryable=%v)", ev.Error, ev.Retryable)
		}
		parts = append(parts, s)
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// historyTestSplit 返回 Turn 的用户消息与助手消息；不是一条用户消息加一条助手消息时测试失败。
func historyTestSplit(t *testing.T, turn pluginbridge.HistoryTurn) (user, assistant pluginbridge.HistoryMessage) {
	t.Helper()
	if len(turn.Messages) != 2 || turn.Messages[0].Role != historyRoleUser || turn.Messages[1].Role != historyRoleAssistant {
		roles := make([]string, 0, len(turn.Messages))
		for _, m := range turn.Messages {
			roles = append(roles, m.Role)
		}
		t.Fatalf("Turn %s 应由一条用户消息及其后的助手消息组成（需求 17.3），实际角色为 %v", turn.TurnID, roles)
	}
	if turn.Messages[1].Progress == nil {
		t.Fatalf("Turn %s 的助手消息缺少 Progress", turn.TurnID)
	}
	return turn.Messages[0], turn.Messages[1]
}

// historyTestKeys 返回各 Turn 的“TurnID|OrderKey”。
func historyTestKeys(turns []pluginbridge.HistoryTurn) []string {
	out := make([]string, 0, len(turns))
	for _, turn := range turns {
		out = append(out, turn.TurnID+"|"+turn.OrderKey)
	}
	return out
}

// historyTestAttachments 返回消息 metadata.attachments 中的图片描述。
func historyTestAttachments(m pluginbridge.HistoryMessage) []map[string]any {
	atts, _ := m.Metadata[attachmentMetadataKey].([]map[string]any)
	return atts
}

// historyTestRequests 返回 mark 之后插件对会话 sessionID 发出的 method 请求。
func historyTestRequests(h *harness, mark int64, method, sessionID string) []fakeacp.Record {
	var out []fakeacp.Record
	for _, r := range h.requestsSince(mark) {
		if r.Method == method && r.SessionID == sessionID {
			out = append(out, r)
		}
	}
	return out
}

// historyTestParam 返回请求参数中 path 指定的字段（例如 "_meta.kiro.replayLimit"）的 JSON 值；没有时返回空串。
func historyTestParam(t *testing.T, r fakeacp.Record, path string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(r.Params, &v); err != nil {
		t.Fatalf("解析 %s 的参数失败：%v", r.Method, err)
	}
	for _, key := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return ""
		}
		v = m[key]
	}
	if v == nil {
		return ""
	}
	data, _ := json.Marshal(v)
	return strings.Trim(string(data), `"`)
}

// 覆盖：需求 17.1、17.2、17.3、17.6、11.7（Limit 为 0 时从新到旧推送最近 20 个 Turn，每个为 initial、append、Revision 1，
// 随后是 end；每个 Turn 是一条用户消息加助手消息，工具调用是 Kind 为 tool、CallID 为 toolCallId 的步骤，标题与状态（含
// 失败的工具）与场景一致；不含思考内容；图片只在用户消息的 metadata.attachments 中带 name、mime_type 与 kind）。
func TestHistoryReadsLatestTurnsNewestFirst(t *testing.T) {
	h := harnessNew(t, harnessConformanceScenario(t))
	events := historyTestRead(t, h, historyTestS1, 0)
	turns := historyTestTurns(t, events)
	if len(turns) != historyMaxTurns {
		t.Fatalf("Limit 为 0 时应推送 20 个 Turn，实际 %d 个：%s", len(turns), historyTestDescribe(events))
	}
	seen := map[string]bool{}
	for i, turn := range turns {
		round := historyTestS1Turns - i // 从新到旧：第 21、20……2 轮
		user, assistant := historyTestSplit(t, turn)
		if turn.TurnID == "" || seen[turn.TurnID] || turn.TurnID != user.ID {
			t.Errorf("第 %d 轮的 TurnID 应为用户消息的 messageId 且不重复，实际 TurnID %q、用户消息 ID %q", round, turn.TurnID, user.ID)
		}
		seen[turn.TurnID] = true
		if len(turn.OrderKey) != 16 || (i > 0 && turn.OrderKey >= turns[i-1].OrderKey) {
			t.Errorf("第 %d 轮的 OrderKey %q 应为 16 位数字，且从新到旧严格递减", round, turn.OrderKey)
		}
		if want := fmt.Sprintf("历史第 %d 轮：用户消息", round); user.Content != want {
			t.Errorf("第 %d 轮的用户消息应为 %q，实际为 %q", round, want, user.Content)
		}
		if want := fmt.Sprintf("历史第 %d 轮：助手回复", round); assistant.Content != want {
			t.Errorf("第 %d 轮的助手消息应为 %q（不含思考内容，需求 17.6），实际为 %q", round, want, assistant.Content)
		}
		if assistant.Status != statusCompleted || assistant.Progress.Status != statusCompleted || assistant.Progress.CompletedAt.IsZero() {
			t.Errorf("第 %d 轮已结束，助手消息与 Progress 应为 completed，实际为 %q/%q", round, assistant.Status, assistant.Progress.Status)
		}
		steps := assistant.Progress.Steps
		if len(steps) != 4 {
			t.Fatalf("第 %d 轮应有 4 个工具步骤，实际 %d 个", round, len(steps))
		}
		for j, step := range steps {
			want := statusCompleted
			if round == historyTestS1Turns && j == 3 {
				want = statusFailed
			}
			if step.Kind != historyStepKindTool || step.CallID == "" || step.ID != step.CallID ||
				step.Title != fmt.Sprintf("历史第 %d 轮：工具 %d", round, j+1) || step.Status != want ||
				step.Detail != fmt.Sprintf("%d-%d", round, j+1) {
				t.Errorf("第 %d 轮第 %d 个工具步骤不正确（需求 17.3）：%+v，期望状态 %s", round, j+1, step, want)
			}
		}
		atts := historyTestAttachments(user)
		switch {
		case round != historyTestS1Turns && (len(atts) != 0 || user.Metadata != nil):
			t.Errorf("第 %d 轮没有图片，用户消息不应带 metadata：%v", round, user.Metadata)
		case round == historyTestS1Turns:
			want := map[string]any{"name": "图片 1", "mime_type": "image/png", "kind": "image"}
			if len(atts) != 1 || fmt.Sprint(atts[0]) != fmt.Sprint(want) {
				t.Errorf("第 21 轮的图片应只带 name、mime_type 与 kind（需求 11.7），实际为 %v", atts)
			}
		}
		for _, text := range []string{user.Content, assistant.Content} {
			if strings.Contains(text, "思考内容") {
				t.Errorf("第 %d 轮的历史中出现了思考内容（需求 17.6）", round)
			}
		}
	}
	for _, ev := range events {
		line, err := bridgeserver.EncodeHistoryStreamEvent(historyTestStreamID, ev)
		if err != nil || len(line) >= bridgeserver.MaxLineBytes || strings.Contains(string(line), historyTestPNG) {
			t.Errorf("history.stream 行应能编码、小于 2 MiB 且不含图片的 base64 数据（需求 11.7）：err=%v，%d 字节", err, len(line))
		}
	}
}

// 覆盖：需求 17.10、9.7（会话没有插件发起的 Active_Turn 时以 replayLimit 加载，再以非空 beforeMessageId 向前翻页，凑够
// 20 个 Turn 即停；读完释放计数，会话随即关闭）。
func TestHistoryReadLoadsPagesAndReleases(t *testing.T) {
	h := harnessNew(t, harnessConformanceScenario(t))
	mark := h.mark()
	historyTestTurns(t, historyTestRead(t, h, historyTestS1, 0))

	loads := historyTestRequests(h, mark, kiro.MethodSessionLoad, historyTestS1)
	if len(loads) != 1 || historyTestParam(t, loads[0], "_meta.kiro.replayLimit") == "" {
		t.Fatalf("读取未打开的会话应以 replayLimit 加载一次（需求 17.10），实际 %d 次", len(loads))
	}
	pages := historyTestRequests(h, mark, kiro.MethodKiroSessionHistory, historyTestS1)
	if len(pages) == 0 {
		t.Fatal("S1 的回放不足 20 个 Turn，应以 _kiro/session/history 向前翻页")
	}
	for _, p := range pages {
		if historyTestParam(t, p, "beforeMessageId") == "" {
			t.Errorf("_kiro/session/history 必须带非空 beforeMessageId（需求 17.10）：%s", p.Params)
		}
	}
	h.waitReleased(historyTestS1)
	if n := len(historyTestRequests(h, mark, kiro.MethodSessionClose, historyTestS1)); n != 1 {
		t.Errorf("读完之后应调用一次 session/close（需求 9.7），实际 %d 次", n)
	}
}

// 覆盖：需求 17.1、17.4（N 为 Limit 与 20 中的较小值，Limit 小于 1 时为 20；同一 Turn 在多次读取中的 TurnID 与 OrderKey
// 相同）。
func TestHistoryLimitWindowAndStableIDs(t *testing.T) {
	h := harnessNew(t, harnessConformanceScenario(t))
	first := historyTestKeys(historyTestTurns(t, historyTestRead(t, h, historyTestS1, 0)))
	for _, c := range []struct{ limit, want int }{{2, 2}, {1, 1}, {-3, 20}, {25, 20}, {20, 20}, {0, 20}} {
		got := historyTestKeys(historyTestTurns(t, historyTestRead(t, h, historyTestS1, c.limit)))
		if len(got) != c.want {
			t.Errorf("Limit 为 %d 时应推送 %d 个 Turn，实际 %d 个", c.limit, c.want, len(got))
			continue
		}
		if !slices.Equal(got, first[:len(got)]) {
			t.Errorf("Limit 为 %d 时的 TurnID 与 OrderKey 应与第一次读取相同（需求 17.4）：\n  第一次 %v\n  这一次 %v", c.limit, first[:len(got)], got)
		}
	}
	h.waitReleased(historyTestS1)
}

// historyTestRunningScenario 返回会话 sessionID 的场景：一个已完成的 Turn，以及其他客户端（Kiro IDE）进行中的 Turn——
// 加载的回放末尾带 Synthetic_Closure（合成的工具失败结果与 turn_end）。
func historyTestRunningScenario(sessionID string) *fakeacp.Scenario {
	return &fakeacp.Scenario{Sessions: []fakeacp.SessionSpec{{
		SessionID: sessionID,
		Cwd:       "/workspace/history-running",
		Title:     "其他客户端进行中的会话",
		HeldBy:    &fakeacp.HolderSpec{Name: "Kiro IDE"},
		Turns: []fakeacp.TurnSpec{{User: &fakeacp.UserSpec{Text: "已完成的一轮"},
			Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "已完成的回复"}}}},
		RunningTurn: &fakeacp.TurnSpec{User: &fakeacp.UserSpec{Text: "进行中的一轮"}, Steps: []fakeacp.Step{
			{Type: fakeacp.StepMessage, Text: "正在处理"},
			{Type: fakeacp.StepTool, Title: "进行中的工具", Command: "sleep 10"},
		}},
	}}}
}

// 覆盖：需求 17.11（以 Synthetic_Closure 收尾的 Turn 不取合成的工具失败结果与 turn_end：助手消息与进度保持进行中，
// 并标注“可能仍在其他客户端进行”）。
func TestHistorySyntheticClosureKeepsTurnRunning(t *testing.T) {
	const sess = "sess_history-test-running"
	h := harnessNew(t, historyTestRunningScenario(sess))
	turns := historyTestTurns(t, historyTestRead(t, h, sess, 0))
	if len(turns) != 2 {
		t.Fatalf("应推送 2 个 Turn，实际 %d 个", len(turns))
	}
	synthetic := 0
	for _, r := range h.log().NotificationsOut("session/update") {
		if r.SessionID == sess && strings.Contains(string(r.Params), "-synthetic") {
			synthetic++
		}
	}
	if synthetic == 0 {
		t.Fatal("场景的回放应带 Synthetic_Closure")
	}

	user, assistant := historyTestSplit(t, turns[0])
	if user.Content != "进行中的一轮" || assistant.Status != statusRunning || assistant.Progress.Status != statusRunning ||
		!assistant.Progress.CompletedAt.IsZero() {
		t.Errorf("以合成收尾结束的 Turn 应保持进行中：用户消息 %q，助手 %q，进度 %q", user.Content, assistant.Status, assistant.Progress.Status)
	}
	if !strings.Contains(assistant.Content, "正在处理") || !strings.Contains(assistant.Content, "可能仍在其他客户端进行") ||
		assistant.Metadata[historyMetaElsewhere] != true {
		t.Errorf("助手消息应保留回复并标注“可能仍在其他客户端进行”，实际正文 %q、metadata %v", assistant.Content, assistant.Metadata)
	}
	steps := assistant.Progress.Steps
	if len(steps) != 1 || steps[0].Title != "进行中的工具" || steps[0].Status != statusRunning || strings.Contains(steps[0].Detail, "interrupted") {
		t.Errorf("合成的工具失败结果不应作为工具的结果：%+v", steps)
	}

	_, done := historyTestSplit(t, turns[1])
	if done.Status != statusCompleted || strings.Contains(done.Content, "其他客户端") || done.Metadata != nil {
		t.Errorf("已完成的 Turn 不应受影响：状态 %q、正文 %q、metadata %v", done.Status, done.Content, done.Metadata)
	}
	h.waitReleased(sess)
}

// 覆盖：需求 6.4、17.3（Hub 读取插件 stdout 的单行上限为 2 MiB：超长的回复与工具输出按预算截断并标注“内容过长，
// 已截断”，turn 事件编码后小于 2 MiB）。
func TestHistoryTruncatesOversizedTurn(t *testing.T) {
	const sess = "sess_history-test-huge"
	sc := harnessSessionScenario(sess)
	sc.Sessions[0].Turns = []fakeacp.TurnSpec{{User: &fakeacp.UserSpec{Text: "超长的一轮"}, Steps: []fakeacp.Step{
		{Type: fakeacp.StepMessage, Text: strings.Repeat("长", 1<<20)}, // 3 MiB
		{Type: fakeacp.StepTool, Title: "大输出", Command: "cat big.log", Output: strings.Repeat("x", 3<<20)},
	}}}
	h := harnessNew(t, sc)
	events := historyTestRead(t, h, sess, 0)
	turns := historyTestTurns(t, events)
	if len(turns) != 1 {
		t.Fatalf("应推送 1 个 Turn，实际 %d 个", len(turns))
	}
	line, err := bridgeserver.EncodeHistoryStreamEvent(historyTestStreamID, events[0])
	if err != nil || len(line) >= historyEventBudget {
		t.Fatalf("turn 事件编码后应小于 %d 字节，实际 %d 字节（err=%v）", historyEventBudget, len(line), err)
	}
	user, assistant := historyTestSplit(t, turns[0])
	if user.Content != "超长的一轮" || user.Metadata != nil {
		t.Errorf("用户消息不长，不应截断：%q、%v", user.Content, user.Metadata)
	}
	if !strings.HasPrefix(assistant.Content, strings.Repeat("长", 1000)) || !strings.HasSuffix(assistant.Content, "内容过长，已截断）") ||
		assistant.Metadata[historyMetaTruncated] != true {
		t.Errorf("超长的回复应截断并标注（%d 字节），metadata %v", len(assistant.Content), assistant.Metadata)
	}
	steps := assistant.Progress.Steps
	if len(steps) != 1 || steps[0].Title != "大输出" || !strings.HasSuffix(steps[0].Detail, "内容过长，已截断）") ||
		len([]rune(steps[0].Detail)) > historyMaxDetailRunes+len([]rune(historyTruncatedMark)) {
		t.Errorf("超长的工具输出应截断并标注，实际 %d 个步骤", len(steps))
	}
	if !slices.ContainsFunc(h.logLines(), func(l string) bool { return strings.Contains(l, string(historyMsgTrimmed)) }) {
		t.Error("截断 turn 事件时应记录中文日志")
	}
	h.waitReleased(sess)
}

// historyTestReadError 读取一次历史，返回唯一的 error 事件；流不是只推送一个 error 事件并关闭 channel 时测试失败。
func historyTestReadError(t *testing.T, h *harness, sessionID string) pluginbridge.HistoryStreamEvent {
	t.Helper()
	events := historyTestRead(t, h, sessionID, 0)
	if len(events) != 1 || events[0].Type != historyEventError {
		t.Fatalf("读取失败时应只推送一个 error 事件并结束（需求 17.7），实际事件：%s", historyTestDescribe(events))
	}
	return events[0]
}

// 覆盖：需求 17.7、17.8（历史无法读取时推送含中文原因与 retryable 的 error 事件并结束；会话正被其他 Kiro 客户端使用时
// retryable 为 true 并使用需求 9.4 的提示）。
func TestHistoryReadFailureEndsWithError(t *testing.T) {
	const sess = "sess_history-test-fail"
	failing := func(f fakeacp.Fault) *fakeacp.Scenario {
		sc := harnessSessionScenario(sess)
		sc.Faults = []fakeacp.Fault{f}
		return sc
	}

	t.Run("会话不存在", func(t *testing.T) {
		h := harnessNew(t, harnessSessionScenario(sess))
		mark := h.mark()
		ev := historyTestReadError(t, h, "sess_history-test-missing")
		if ev.Retryable || !strings.Contains(ev.Error, "不存在") || strings.Contains(ev.Error, staleTargetPrefix) {
			t.Errorf("会话不存在时 retryable 应为 false，原因为中文且不带前缀，实际 %q、%v", ev.Error, ev.Retryable)
		}
		if n := len(historyTestRequests(h, mark, kiro.MethodSessionLoad, "sess_history-test-missing")); n != 0 {
			t.Errorf("会话不存在时不应加载，实际 session/load %d 次", n)
		}
	})

	t.Run("加载失败", func(t *testing.T) {
		h := harnessNew(t, failing(fakeacp.Fault{Method: kiro.MethodSessionLoad, SessionID: sess,
			Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetInternal}}))
		ev := historyTestReadError(t, h, sess)
		if !ev.Retryable || !strings.Contains(ev.Error, "读取会话正文失败") {
			t.Errorf("加载失败时应给出中文原因且可重试，实际 %q、%v", ev.Error, ev.Retryable)
		}
		h.waitReleased(sess)
	})

	t.Run("会话正被其他客户端使用", func(t *testing.T) {
		h := harnessNew(t, failing(fakeacp.Fault{Method: kiro.MethodSessionLoad, SessionID: sess,
			Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetHeldElsewhere, Holder: "Kiro IDE"}}))
		ev := historyTestReadError(t, h, sess)
		if !ev.Retryable || !strings.Contains(ev.Error, "该会话正由其他 Kiro 客户端（Kiro IDE）打开") || strings.Contains(ev.Error, "pid") {
			t.Errorf("会话被占用时 retryable 应为 true 并使用会话占用的提示（需求 17.8），实际 %q、%v", ev.Error, ev.Retryable)
		}
	})

	t.Run("翻页失败", func(t *testing.T) {
		sc := harnessConformanceScenario(t)
		sc.Faults = append(sc.Faults, fakeacp.Fault{Method: kiro.MethodKiroSessionHistory,
			Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetInternal}})
		h := harnessNew(t, sc)
		ev := historyTestReadError(t, h, historyTestS1)
		if !ev.Retryable || ev.Error == "" {
			t.Errorf("翻页失败时应给出原因且可重试，实际 %q、%v", ev.Error, ev.Retryable)
		}
		h.waitReleased(historyTestS1)
	})
}

// 覆盖：需求 17.9、9.7（cancelHistoryStream 之后 1 秒内停止该流并释放资源：加载进行中取消时 channel 立即关闭、不推送
// 任何事件，迟到打开的会话随即关闭）。
func TestHistoryCancelDuringReadStopsWithinOneSecond(t *testing.T) {
	const sess = "sess_history-test-cancel"
	sc := harnessSessionScenario(sess)
	sc.Faults = []fakeacp.Fault{{Method: kiro.MethodSessionLoad, SessionID: sess, DelayMs: 1500}}
	h := harnessNew(t, sc)
	mark := h.mark()
	hs := h.readHistory(h.native(sess), pluginbridge.HistoryStreamRequest{StreamID: historyTestStreamID, Limit: 5})
	h.eventually("Fake 收到 session/load", func() bool {
		return len(historyTestRequests(h, mark, kiro.MethodSessionLoad, sess)) > 0
	})

	start := time.Now()
	hs.stop()
	hs.waitClosed("取消之后 channel 关闭")
	if d := time.Since(start); d > time.Second {
		t.Errorf("取消之后应在 1 秒内停止（需求 17.9），实际用了 %v", d)
	}
	if got := hs.snapshot(); len(got) != 0 {
		t.Errorf("取消之后不应推送任何事件，实际 %s", historyTestDescribe(got))
	}
	h.waitLog("迟到的加载完成", func(l *fakeacp.Log) bool {
		return slices.ContainsFunc(l.Calls(kiro.MethodSessionLoad), func(r fakeacp.Record) bool {
			_, ok := l.ResponseTo(r)
			return ok && r.SessionID == sess
		})
	})
	h.waitReleased(sess)
	h.eventually("历史流撤销登记", func() bool { return historyTestStreamCount(h) == 0 })
}

// 覆盖：需求 17.1、4.12（缺少会话 ID 时返回参数错误；adapter.close 之后返回插件正在关闭的错误，不再建立历史流）。
func TestHistoryRejectsInvalidRequests(t *testing.T) {
	const sess = "sess_history-test-reject"
	h := harnessNew(t, harnessSessionScenario(sess))
	if _, err := h.a.ReadHistoryStream(h.ctx, pluginbridge.NativeSession{PluginID: PluginID}, pluginbridge.HistoryStreamRequest{}); err == nil ||
		!strings.Contains(err.Error(), "参数错误") {
		t.Errorf("缺少会话 ID 时应返回参数错误，实际为 %v", err)
	}
	if err := h.a.Close(h.reqCtx()); err != nil {
		t.Fatalf("adapter.close 失败：%v", err)
	}
	if _, err := h.a.ReadHistoryStream(h.ctx, h.native(sess), pluginbridge.HistoryStreamRequest{Limit: 1}); err == nil ||
		!strings.Contains(err.Error(), "插件正在关闭") {
		t.Errorf("adapter.close 之后应返回插件正在关闭的错误，实际为 %v", err)
	}
}
