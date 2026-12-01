package adapter

// 本文件测试历史流对引导消息的处理（任务 25.1；docs/CONTRACT.md“Kiro CLI 3.8.0 复核”中留到下一个检查点的第 1 项；
// 需求 17.1、17.3、17.4、17.10、11.7 与 Hub 的 2 MiB 单行上限）：Kiro 自带客户端在 Turn 进行中经 _session/steer 投递的
// 引导消息并入当前 Turn，是助手消息 Progress 中 Kind 为 status 的步骤；Turn 结束后的边界标记被跳过；分页从引导消息处
// 切开、或经回放与 _kiro/session/history 两条路径读取时，TurnID、OrderKey 与内容不变。测试辅助以 historyTest 开头。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// ---- Kiro CLI 3.8.0 的实测夹具 ----

// historyTestExchange 是实测夹具中的一步（docs/CONTRACT.md 的“夹具清单与格式”）。
type historyTestExchange struct {
	Step          string            `json:"step"`
	Result        json.RawMessage   `json:"result"`
	Notifications []json.RawMessage `json:"notifications"`
}

// historyTestFixtureStep 读取 conformance/fakeacp/testdata/kiro-3.8.0 下夹具 name 中的步骤 step。
func historyTestFixtureStep(t *testing.T, name, step string) historyTestExchange {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "conformance", "fakeacp", "testdata", "kiro-3.8.0", name))
	if err != nil {
		t.Fatalf("读取夹具 %s 失败：%v", name, err)
	}
	var f struct {
		Exchanges []historyTestExchange `json:"exchanges"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("解析夹具 %s 失败：%v", name, err)
	}
	for _, e := range f.Exchanges {
		if e.Step == step {
			return e
		}
	}
	t.Fatalf("夹具 %s 中没有步骤 %s", name, step)
	return historyTestExchange{}
}

// historyTestReplayEntries 把 session/load 响应之前推送的回放（带回放标记的 session/update）转成正文条目：与
// SessionManager 一样标为回放、删去图片数据并标注 Synthetic_Closure（bodyHistoryEntries 对翻页结果做同样的处理）。
func historyTestReplayEntries(t *testing.T, ex historyTestExchange) []kiro.TranscriptEntry {
	t.Helper()
	var updates []kiro.SessionUpdate
	for _, raw := range ex.Notifications {
		var n struct {
			Method string `json:"method"`
			Params struct {
				Update kiro.SessionUpdate `json:"update"`
			} `json:"params"`
		}
		if err := json.Unmarshal(raw, &n); err != nil {
			t.Fatalf("解析通知失败：%v", err)
		}
		if n.Method == kiro.MethodSessionUpdate && n.Params.Update.IsReplay() {
			updates = append(updates, n.Params.Update)
		}
	}
	return bodyHistoryEntries(updates)
}

// historyTestPageEntries 把一页 _kiro/session/history 的响应转成正文条目（与 readSessionBody 相同）。
func historyTestPageEntries(t *testing.T, ex historyTestExchange) []kiro.TranscriptEntry {
	t.Helper()
	var page kiro.HistoryPage
	if err := json.Unmarshal(ex.Result, &page); err != nil {
		t.Fatalf("解析 history 响应失败：%v", err)
	}
	return bodyHistoryEntries(page.Updates)
}

// historyTestAssemble 按 historyInitialEvents 的方式把正文组装成最近 limit 个 Turn（从旧到新；没有插件 Turn，不用快照）。
func historyTestAssemble(entries []kiro.TranscriptEntry, limit int, complete bool) []pluginbridge.HistoryTurn {
	var turns []pluginbridge.HistoryTurn
	for _, s := range historySelect(entries, historySegments(entries), limit, complete) {
		d := historyEntriesData(entries[s.start:s.end])
		id, key := historyTurnKey(&d)
		turns = append(turns, historyBuildTurn(&d, id, key))
	}
	return turns
}

// historyTestJSON 返回 v 的 JSON 编码，用来逐项比较组装结果。
func historyTestJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("编码失败：%v", err)
	}
	return string(data)
}

// historyTestWithoutCompletion 返回 turn 去掉各消息 UpdatedAt 与 Progress.CompletedAt 之后的 JSON 编码。
func historyTestWithoutCompletion(t *testing.T, turn pluginbridge.HistoryTurn) string {
	t.Helper()
	msgs := slices.Clone(turn.Messages)
	for i := range msgs {
		msgs[i].UpdatedAt = time.Time{}
		if p := msgs[i].Progress; p != nil {
			cp := *p
			cp.CompletedAt = time.Time{}
			msgs[i].Progress = &cp
		}
	}
	turn.Messages = msgs
	return historyTestJSON(t, turn)
}

// 覆盖：需求 17.3、17.4、17.6（Kiro CLI 3.8.0 实测：审批待处理时投递的引导消息并入同一个 Turn，是助手消息 Progress 中
// 排在工具步骤之后、Kind 为 status 的步骤，标题为“用户追加：”加文本；Turn 结束后的边界标记被跳过，不产生空 Turn；用户
// 消息与助手正文不含引导文本；回放与 _kiro/session/history 得到相同的 TurnID、OrderKey、正文与步骤）。
func TestHistorySteerFixtureSingleTurn(t *testing.T) {
	replay := historyTestReplayEntries(t, historyTestFixtureStep(t, "session_load_replay_limit.json", "p4.session_load_after_exit.1"))
	// 这一页以 turn_end 为游标，不含 turn_end 与其后的边界标记，状态与完成时间取 turn_completion。
	page := historyTestPageEntries(t, historyTestFixtureStep(t, "kiro_session_history_with_turns.json",
		"p1.session_history_before_turn_end_limit100"))
	if !slices.ContainsFunc(replay, func(e kiro.TranscriptEntry) bool { return e.Update.IsSteeringBoundary() }) {
		t.Fatal("夹具的回放中应有引导边界标记")
	}

	const (
		userID  = "0f63630d-8db6-4cb9-a739-19e74141cce3"
		toolID  = "run_command_toolu_bdrk_016G23vxJYDN2mYAZ1vergfs"
		steerID = "steer-fd5238cf-9d0d-47ec-9879-bb134397cea8"
	)
	wantKey := historyOrderKey(historyTime("2026-12-01T05:46:28.022Z")) // turn_start 的时间
	var stripped []string
	for _, c := range []struct {
		what    string
		entries []kiro.TranscriptEntry
	}{{"回放", replay}, {"history", page}} {
		if n := historyCountTurns(c.entries); n != 1 {
			t.Errorf("%s：以用户消息开头的 Turn 数 = %d，期望 1（引导消息与边界标记不开始新 Turn）", c.what, n)
		}
		turns := historyTestAssemble(c.entries, historyMaxTurns, true)
		if len(turns) != 1 {
			t.Fatalf("%s：含一次引导消息的会话应只组装出 1 个 Turn，实际 %d 个", c.what, len(turns))
		}
		turn := turns[0]
		user, assistant := historyTestSplit(t, turn)
		if turn.TurnID != userID || user.ID != userID || turn.OrderKey != wantKey {
			t.Errorf("%s：TurnID 应为普通用户消息的 messageId，OrderKey 取 turn_start（需求 17.4），实际 %q、%q、%q",
				c.what, turn.TurnID, user.ID, turn.OrderKey)
		}
		if user.Content != "<占位：用户消息>" || assistant.Content != "<占位：助手回复片段>" || assistant.Status != statusCompleted {
			t.Errorf("%s：用户消息与助手正文不应含引导文本，实际 %q、%q（%s）", c.what, user.Content, assistant.Content, assistant.Status)
		}
		steps := assistant.Progress.Steps
		if len(steps) != 2 {
			t.Fatalf("%s：应有工具与引导消息两个步骤，实际 %+v", c.what, steps)
		}
		if s := steps[0]; s.Kind != historyStepKindTool || s.CallID != toolID || s.Status != statusCompleted {
			t.Errorf("%s：第一个步骤应为已完成的工具调用，实际 %+v", c.what, s)
		}
		if s := steps[1]; s.ID != steerID || s.Kind != historyStepKindStatus || s.CallID != "" || s.Title != "用户追加：<占位：引导消息>" ||
			s.Detail != "<占位：引导消息>" || s.Status != statusCompleted || !s.CreatedAt.Equal(historyTime("2026-12-01T05:46:40.446Z")) {
			t.Errorf("%s：引导消息应是排在工具之后、Kind 为 status 的步骤，实际 %+v", c.what, s)
		}
		stripped = append(stripped, historyTestWithoutCompletion(t, turn))
	}
	if stripped[0] != stripped[1] {
		t.Errorf("回放与 history 除完成时间外应得到相同的 Turn：\n  回放    %s\n  history %s", stripped[0], stripped[1])
	}
}

// ---- 构造的正文 ----

// historyTestAt 设置条目的 timestamp。
func historyTestAt(e kiro.TranscriptEntry, ts string) kiro.TranscriptEntry {
	e.Update.Meta.Kiro.Timestamp = ts
	return e
}

// historyTestSteer 返回 messageId 为 id、文本为 text 的引导消息（source 为 steer，没有 userMessageTag）。
func historyTestSteer(id, text string) kiro.TranscriptEntry {
	e := historyTestChunk(kiro.UpdateUserMessageChunk, id, text)
	e.Update.Meta.Kiro.Source = kiro.UserSourceSteer
	return e
}

// historyTestBoundary 返回 messageId 为 id 的引导边界标记：文本为空，steeringClearedIds 为 cleared。
func historyTestBoundary(id string, cleared ...string) kiro.TranscriptEntry {
	e := historyTestSteer(id, "")
	e.Update.Meta.Kiro.SteeringClearedIDs = cleared
	return e
}

// historyTestTool 返回 toolCallId 为 id、标题为 title 的已完成工具调用。
func historyTestTool(id, title string) kiro.TranscriptEntry {
	u := kiro.SessionUpdate{SessionUpdate: kiro.UpdateToolCall, ToolCallID: id, Title: title, Status: "completed"}
	u.Meta.Kiro.MessageID = id + "-call"
	return kiro.TranscriptEntry{Update: u, Replay: true}
}

// historyTestStepNames 把步骤写成“tool:<标题>”或“status:<Detail>”。
func historyTestStepNames(steps []pluginbridge.HistoryProgressStep) []string {
	out := make([]string, 0, len(steps))
	for _, s := range steps {
		switch s.Kind {
		case historyStepKindStatus:
			out = append(out, "status:"+s.Detail)
		default:
			out = append(out, s.Kind+":"+s.Title)
		}
	}
	return out
}

// 覆盖：需求 17.3、17.4、11.7（引导消息并入它之前的 Turn，与工具步骤按出现顺序排列，同一 messageId 的内容块合为一条；
// 图片只作为用户消息的元数据，不含数据；边界标记不影响分段；从任意位置切开正文（包括正好切在引导消息上）时，不完整的
// 开头一段不计入、不推送，其余 Turn 与完整正文的结果逐项相同；正文已到会话开头时，以引导消息开头的一段与其他没有用户
// 消息的开头一样处理）。
func TestHistorySteerSegmentsAndCuts(t *testing.T) {
	image := kiro.SessionUpdate{SessionUpdate: kiro.UpdateUserMessageChunk,
		Content: &kiro.ContentBlock{Type: kiro.ContentTypeImage, MimeType: "image/png", Data: historyTestPNG + "AAAA"}}
	image.Meta.Kiro.MessageID, image.Meta.Kiro.Source = "s3", kiro.UserSourceSteer
	entries := []kiro.TranscriptEntry{
		historyTestAt(historyTestChunk(kiro.UpdateUserMessageChunk, "u1", "第一轮"), "2026-12-01T10:00:01.000Z"),
		historyTestAt(historyTestInfo(kiro.InfoTurnStart, "", "t1-turn-start"), "2026-12-01T10:00:02.000Z"),
		historyTestAt(historyTestTool("tc1", "工具一"), "2026-12-01T10:00:03.000Z"),
		historyTestAt(historyTestSteer("s1", "追加一"), "2026-12-01T10:00:04.000Z"), // 3
		historyTestAt(historyTestChunk(kiro.UpdateAgentMessageChunk, "a1", "回复一"), "2026-12-01T10:00:05.000Z"),
		historyTestAt(historyTestInfo(kiro.InfoTurnEnd, kiro.StopReasonEndTurn, "t1-turn-end"), "2026-12-01T10:00:06.000Z"),
		historyTestAt(historyTestBoundary("steering_boundary_1", "s1"), "2026-12-01T10:00:07.000Z"),
		historyTestAt(historyTestChunk(kiro.UpdateUserMessageChunk, "u2", "第二轮"), "2026-12-01T10:01:01.000Z"), // 7
		historyTestAt(historyTestInfo(kiro.InfoTurnStart, "", "t2-turn-start"), "2026-12-01T10:01:02.000Z"),
		historyTestAt(historyTestSteer("s2", "追加二"), "2026-12-01T10:01:03.000Z"), // 9
		historyTestAt(historyTestTool("tc2", "工具二"), "2026-12-01T10:01:04.000Z"),
		historyTestAt(historyTestSteer("s3", "追加三"), "2026-12-01T10:01:05.000Z"),
		{Update: bodyStripImages(image), Replay: true},
		historyTestAt(historyTestSteer("s-empty", "  "), "2026-12-01T10:01:06.000Z"),
		historyTestAt(historyTestChunk(kiro.UpdateAgentMessageChunk, "a2", "回复二"), "2026-12-01T10:01:07.000Z"),
		historyTestAt(historyTestInfo(kiro.InfoTurnEnd, kiro.StopReasonEndTurn, "t2-turn-end"), "2026-12-01T10:01:08.000Z"),
		historyTestAt(historyTestBoundary("steering_boundary_2", "s2", "s3", "s-empty"), "2026-12-01T10:01:09.000Z"),
	}
	if segs := historySegments(entries); fmt.Sprint(segs) != fmt.Sprint([]historySegment{{0, 6, true}, {7, 16, true}}) {
		t.Fatalf("引导消息不开始新 Turn、边界标记被跳过，分段应为两个 Turn，实际 %v", segs)
	}
	full := historyTestAssemble(entries, historyMaxTurns, true)
	if len(full) != 2 {
		t.Fatalf("应组装出 2 个 Turn，实际 %d 个", len(full))
	}
	wantSteps := [][]string{{"tool:工具一", "status:追加一"}, {"status:追加二", "tool:工具二", "status:追加三"}}
	for i, turn := range full {
		user, assistant := historyTestSplit(t, turn)
		if got := historyTestStepNames(assistant.Progress.Steps); !slices.Equal(got, wantSteps[i]) {
			t.Errorf("第 %d 个 Turn 的步骤应按出现顺序排列（没有文本的引导消息不成为步骤），实际 %v，期望 %v", i+1, got, wantSteps[i])
		}
		if want := fmt.Sprintf("u%d", i+1); turn.TurnID != want || user.ID != want {
			t.Errorf("第 %d 个 Turn 的 TurnID 应为普通用户消息的 messageId %s，实际 %q", i+1, want, turn.TurnID)
		}
		if strings.Contains(user.Content, "追加") || strings.Contains(assistant.Content, "追加") {
			t.Errorf("第 %d 个 Turn 的用户消息与助手正文不应含引导文本：%q、%q", i+1, user.Content, assistant.Content)
		}
	}
	if want := historyOrderKey(historyTime("2026-12-01T10:01:02.000Z")); full[1].OrderKey != want {
		t.Errorf("第二个 Turn 的 OrderKey 应取 turn_start（%s），实际 %s", want, full[1].OrderKey)
	}
	user2, _ := historyTestSplit(t, full[1])
	if atts := historyTestAttachments(user2); len(atts) != 1 || fmt.Sprint(atts[0]) != fmt.Sprint(map[string]any{"name": "图片 1", "mime_type": "image/png", "kind": "image"}) {
		t.Errorf("引导消息中的图片应只作为用户消息的元数据（需求 11.7），实际 %v", atts)
	}
	if strings.Contains(historyTestJSON(t, full), historyTestPNG) {
		t.Error("组装结果不应含图片的 base64 数据（需求 11.7）")
	}

	// 从每个位置切开：开头不完整的一段（含正好从引导消息 s1、s2 开始的一段）不计入、不推送，其余与完整正文相同。
	byID := map[string]string{}
	for _, turn := range full {
		byID[turn.TurnID] = historyTestJSON(t, turn)
	}
	for k := 0; k <= len(entries); k++ {
		suffix := entries[k:]
		want := 0
		switch {
		case k == 0:
			want = 2
		case k <= 7:
			want = 1
		}
		turns := historyTestAssemble(suffix, historyMaxTurns, false)
		if n := historyCountTurns(suffix); n != want || len(turns) != want {
			t.Errorf("从第 %d 条切开：完整的 Turn 应有 %d 个，实际计数 %d、推送 %d 个", k, want, n, len(turns))
		}
		for _, turn := range turns {
			if got := historyTestJSON(t, turn); got != byID[turn.TurnID] {
				t.Errorf("从第 %d 条切开时 Turn %s 应与完整正文的结果相同：\n  完整 %s\n  切开 %s", k, turn.TurnID, byID[turn.TurnID], got)
			}
		}
	}

	// 已到会话开头、正文以引导消息开头：与其他没有用户消息的开头一样，有可见内容时保留，TurnID 由该段第一条 messageId 派生。
	head := historyTestAssemble(entries[3:], historyMaxTurns, true)
	if len(head) != 2 || head[0].TurnID != "turn:s1" || len(head[0].Messages) != 1 || head[1].TurnID != "u2" {
		t.Fatalf("以引导消息开头的会话应保留开头一段：%s", historyTestJSON(t, head))
	}
	if got := historyTestStepNames(head[0].Messages[0].Progress.Steps); !slices.Equal(got, []string{"status:追加一"}) {
		t.Errorf("开头一段的步骤应只有引导消息，实际 %v", got)
	}
}

// 覆盖：需求 17.3 与 Hub 的 2 MiB 单行上限（引导文本与工具输出一样：单条超过 historyMaxDetailRunes 个字符时截断并标注，
// 标题至多 historyMaxTitleRunes 个字符；很多条引导消息让 turn 事件过大时按预算截短或省略较早的步骤）。
func TestHistorySteerTruncation(t *testing.T) {
	long := strings.Repeat("长", historyMaxDetailRunes+10)
	d := historyEntriesData([]kiro.TranscriptEntry{
		historyTestChunk(kiro.UpdateUserMessageChunk, "u", "问题"),
		historyTestSteer("s-long", long),
	})
	turn := historyBuildTurn(&d, "u", "0")
	_, assistant := historyTestSplit(t, turn)
	steps := assistant.Progress.Steps
	if len(steps) != 1 || !strings.HasSuffix(steps[0].Detail, "内容过长，已截断）") ||
		len([]rune(steps[0].Detail)) != historyMaxDetailRunes+len([]rune(historyTruncatedMark)) ||
		len([]rune(steps[0].Title)) > historyMaxTitleRunes || assistant.Metadata[historyMetaTruncated] != true {
		t.Fatalf("超长的引导文本应截断并标注，标题不超过 %d 个字符：%d 个步骤，metadata %v", historyMaxTitleRunes, len(steps), assistant.Metadata)
	}

	entries := []kiro.TranscriptEntry{historyTestChunk(kiro.UpdateUserMessageChunk, "u", "问题")}
	const many = 300 // 每条约 12 KB，合计超过 2 MiB
	for i := 0; i < many; i++ {
		entries = append(entries, historyTestSteer(fmt.Sprintf("s-%03d", i), strings.Repeat("追", historyMaxDetailRunes)))
	}
	d = historyEntriesData(entries)
	big := historyBuildTurn(&d, "u", "0")
	ev := pluginbridge.HistoryStreamEvent{Type: historyEventTurn, Turn: &big}
	size, trimmed := historyFit(historyTestStreamID, &ev)
	if _, ok := historyEncodedSize(historyTestStreamID, ev); !trimmed || !ok || size >= historyEventBudget {
		t.Fatalf("引导消息过多的 Turn 应截到 %d 字节以内，实际 %d 字节（trimmed=%v）", historyEventBudget, size, trimmed)
	}
	kept := ev.Turn.Messages[1].Progress.Steps
	if len(kept) == 0 || kept[len(kept)-1].ID != fmt.Sprintf("s-%03d", many-1) || ev.Turn.Messages[1].Metadata[historyMetaTruncated] != true {
		t.Errorf("应保留最近的引导消息并标注截断：保留 %d 个步骤，metadata %v", len(kept), ev.Turn.Messages[1].Metadata)
	}
}

// ---- 经 Fake 读取 ----

// historyTestSteerScenario 返回会话 sessionID 的场景：两个历史 Turn 都有 Kiro 自带客户端经 _session/steer 投递的引导消息
// （第一轮在工具调用之后；第二轮在工具调用前后各一条），每条引导消息都可以作为回放与 history 窗口的起点（WindowEdge），
// 让分页从引导消息处切开。
func historyTestSteerScenario(sessionID string) *fakeacp.Scenario {
	sc := harnessSessionScenario(sessionID)
	sc.Sessions[0].Turns = []fakeacp.TurnSpec{
		{User: &fakeacp.UserSpec{Text: "第一轮：问题"}, Steps: []fakeacp.Step{
			{Type: fakeacp.StepTool, Title: "第一轮：工具", Command: "echo 1", Output: "1"},
			{Type: fakeacp.StepSteer, Text: "第一轮：追加", WindowEdge: true},
			{Type: fakeacp.StepMessage, Text: "第一轮：回复"},
		}},
		{User: &fakeacp.UserSpec{Text: "第二轮：问题"}, Steps: []fakeacp.Step{
			{Type: fakeacp.StepSteer, Text: "第二轮：追加一", WindowEdge: true},
			{Type: fakeacp.StepTool, Title: "第二轮：工具", Command: "echo 2", Output: "2"},
			{Type: fakeacp.StepSteer, Text: "第二轮：追加二", WindowEdge: true},
			{Type: fakeacp.StepMessage, Text: "第二轮：回复"},
		}},
	}
	return sc
}

// 覆盖：需求 17.1、17.3、17.4（经 Fake 的回放读取：含引导消息的两个 Turn 各推送一次，没有以引导消息为用户消息的 Turn，
// 也没有空 Turn；引导文本是 Kind 为 status 的步骤，与工具步骤按出现顺序排列；回放中的边界标记被跳过；两次读取的 TurnID
// 与 OrderKey 相同）。
func TestHistorySteerMergedIntoTurn(t *testing.T) {
	const sess = "sess_history-test-steer"
	h := harnessNew(t, historyTestSteerScenario(sess))
	first := historyTestTurns(t, historyTestRead(t, h, sess, 0))
	boundaries := 0
	for _, r := range h.log().NotificationsOut("session/update") {
		if r.SessionID == sess && strings.Contains(string(r.Params), kiro.SteeringBoundaryPrefix) {
			boundaries++
		}
	}
	if boundaries != 2 {
		t.Fatalf("场景的回放应带两条引导边界标记，实际 %d 条", boundaries)
	}
	want := []struct {
		user, reply string
		steps       []string
	}{
		{"第二轮：问题", "第二轮：回复", []string{"status:第二轮：追加一", "tool:第二轮：工具", "status:第二轮：追加二"}},
		{"第一轮：问题", "第一轮：回复", []string{"tool:第一轮：工具", "status:第一轮：追加"}},
	}
	if len(first) != len(want) {
		t.Fatalf("应推送 %d 个 Turn，实际 %d 个", len(want), len(first))
	}
	for i, turn := range first {
		user, assistant := historyTestSplit(t, turn)
		if turn.TurnID != user.ID || user.Content != want[i].user || assistant.Content != want[i].reply || assistant.Status != statusCompleted {
			t.Errorf("第 %d 个 Turn：TurnID %q、用户消息 %q（ID %q）、助手 %q（%s）", i+1, turn.TurnID, user.Content, user.ID,
				assistant.Content, assistant.Status)
		}
		if got := historyTestStepNames(assistant.Progress.Steps); !slices.Equal(got, want[i].steps) {
			t.Errorf("第 %d 个 Turn 的步骤 = %v，期望 %v", i+1, got, want[i].steps)
		}
		for _, s := range assistant.Progress.Steps {
			if s.Kind == historyStepKindStatus && (!strings.HasPrefix(s.ID, "steer-") || s.Title != historySteerTitle+s.Detail ||
				s.Status != statusCompleted || s.CallID != "" || s.CreatedAt.IsZero()) {
				t.Errorf("第 %d 个 Turn 的引导消息步骤 = %+v", i+1, s)
			}
		}
	}
	second := historyTestTurns(t, historyTestRead(t, h, sess, 0))
	if a, b := historyTestKeys(first), historyTestKeys(second); !slices.Equal(a, b) {
		t.Errorf("两次读取的 TurnID 与 OrderKey 应相同（需求 17.4）：\n  第一次 %v\n  第二次 %v", a, b)
	}
	h.waitReleased(sess)
}

// historyTestWindowReader 在 h 的 Fake World 上另外组装一个 Adapter（自己的 Fake 实例、ACPClient 与 SessionManager）：
// session/load 的 replayLimit 为 replayLimit 行，_kiro/session/history 每页 pageLimit 行。会话正文与消息 ID 由 World
// 共享，因此可以与 h.a 读到的历史逐项比较。测试结束时关闭。
func historyTestWindowReader(t *testing.T, h *harness, replayLimit, pageLimit int) *Adapter {
	t.Helper()
	red := redact.New()
	logger := redact.NewLogger(&harnessLogBuf{}, red)
	prov := &harnessProvider{world: h.world, log: logger, prober: h.prober}
	client := kiro.NewACPClient(prov, kiro.ClientOptions{Logger: logger})
	sm := kiro.NewSessionManager(kiro.SessionManagerConfig{Client: client, Logger: logger, Now: h.clock.Now, ReplayLimit: replayLimit})
	a := New(Config{Client: client, Sessions: sm, Prober: h.prober, Clock: h.clock, Logger: logger, Redactor: red,
		CloseProcess: func() error { prov.close(); return nil }, HistoryPageLimit: pageLimit})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), harnessTimeout)
		defer cancel()
		_ = a.Close(ctx)
		_ = sm.Close(ctx)
		prov.close()
	})
	return a
}

// historyTestReadVia 经 a 读取一次历史（Live 为 false），等流结束、channel 关闭后返回全部事件。
func historyTestReadVia(t *testing.T, h *harness, a *Adapter, sessionID string, limit int) []pluginbridge.HistoryStreamEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(h.ctx)
	t.Cleanup(cancel)
	ch, err := a.ReadHistoryStream(ctx, h.native(sessionID), pluginbridge.HistoryStreamRequest{StreamID: historyTestStreamID, Limit: limit})
	if err != nil {
		cancel()
		t.Fatalf("ReadHistoryStream 失败：%v", err)
	}
	hs := harnessCollect(t, cancel, ch)
	hs.waitFor("历史流结束", harnessHistoryDone)
	hs.waitClosed("历史流结束后 channel 关闭")
	return hs.snapshot()
}

// historyTestPaging 返回 mark 之后 Fake 对 session/load 响应中的 replayWindow.oldestLoadedMessageId（没有 replayWindow、
// 即回放了整个会话时为空串），以及 _kiro/session/history 请求的 beforeMessageId。
func historyTestPaging(t *testing.T, h *harness, mark int64) (windows, cursors []string) {
	t.Helper()
	for _, r := range h.log().Records {
		switch {
		case r.Seq <= mark:
		case r.Kind == fakeacp.KindResponse && r.Method == kiro.MethodSessionLoad:
			var res struct {
				Meta struct {
					ReplayWindow *struct {
						OldestLoadedMessageID string `json:"oldestLoadedMessageId"`
					} `json:"replayWindow"`
				} `json:"_meta"`
			}
			if err := json.Unmarshal(r.Result, &res); err != nil {
				t.Fatalf("解析 session/load 响应失败：%v", err)
			}
			oldest := ""
			if w := res.Meta.ReplayWindow; w != nil {
				oldest = w.OldestLoadedMessageID
			}
			windows = append(windows, oldest)
		case r.Kind == fakeacp.KindRequest && r.Method == kiro.MethodKiroSessionHistory:
			cursors = append(cursors, historyTestParam(t, r, "beforeMessageId"))
		}
	}
	return windows, cursors
}

// 覆盖：需求 17.4、17.10（分页从引导消息处切开、以及经回放与 _kiro/session/history 两条路径读取时结果不变：同一会话以
// 1 行到整个会话的 replayLimit 加载、每页 2 行向前翻页，推送的 Turn 与整段回放的结果逐项相同，Limit 为 1 时是其中最新
// 的一个；其中既有从引导消息开始的回放窗口，也有以引导消息为游标的翻页）。
func TestHistorySteerWindowsAgree(t *testing.T) {
	const sess = "sess_history-test-steer-window"
	h := harnessNew(t, historyTestSteerScenario(sess))
	ref := historyTestTurns(t, historyTestRead(t, h, sess, 0)) // 默认 replayLimit 200：整段回放，不翻页
	if len(ref) != 2 {
		t.Fatalf("应推送 2 个 Turn，实际 %d 个", len(ref))
	}
	want, wantNewest := historyTestJSON(t, ref), historyTestJSON(t, ref[:1])
	cutAtSteer, pagedFromSteer, whole := false, false, false
	for limit := 1; limit <= 100 && !whole; limit++ {
		mark := h.mark()
		a := historyTestWindowReader(t, h, limit, 2)
		if got := historyTestJSON(t, historyTestTurns(t, historyTestReadVia(t, h, a, sess, 0))); got != want {
			t.Fatalf("replayLimit 为 %d 时推送的 Turn 应与整段回放相同：\n  整段 %s\n  这次 %s", limit, want, got)
		}
		if got := historyTestJSON(t, historyTestTurns(t, historyTestReadVia(t, h, a, sess, 1))); got != wantNewest {
			t.Fatalf("replayLimit 为 %d、Limit 为 1 时应只推送最新的 Turn：\n  期望 %s\n  这次 %s", limit, wantNewest, got)
		}
		windows, cursors := historyTestPaging(t, h, mark)
		if len(windows) != 2 {
			t.Fatalf("replayLimit 为 %d 时两次读取应各加载一次，实际 %d 次", limit, len(windows))
		}
		for _, w := range windows {
			cutAtSteer = cutAtSteer || strings.HasPrefix(w, "steer-")
			whole = whole || w == ""
		}
		for _, c := range cursors {
			if c == "" {
				t.Fatalf("_kiro/session/history 必须带非空 beforeMessageId（需求 17.10）")
			}
			pagedFromSteer = pagedFromSteer || strings.HasPrefix(c, "steer-")
		}
	}
	if !whole || !cutAtSteer || !pagedFromSteer {
		t.Errorf("应覆盖整段回放（%v）、从引导消息开始的回放窗口（%v）与以引导消息为游标的翻页（%v）", whole, cutAtSteer, pagedFromSteer)
	}
	h.waitReleased(sess)
}
