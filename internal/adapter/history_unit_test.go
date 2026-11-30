package adapter

// 本文件测试历史流组装中的纯函数（任务 25.1；需求 17.1、17.3、17.4、17.7、17.8、17.11 与 Hub 的 2 MiB 单行上限）：分段、
// TurnID 与 OrderKey 的派生、状态映射、可重试的判断与单行预算。测试辅助以 historyTest 开头。

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// historyTestChunk 返回 kind 类型、文本为 text 的消息片段条目，messageId 为 id。
func historyTestChunk(kind, id, text string) kiro.TranscriptEntry {
	u := kiro.SessionUpdate{SessionUpdate: kind, Content: &kiro.ContentBlock{Type: kiro.ContentTypeText, Text: text}}
	u.Meta.Kiro.MessageID = id
	return kiro.TranscriptEntry{Update: u, Replay: true}
}

// historyTestImage 返回 messageId 为 id 的用户图片条目（数据已删去）。
func historyTestImage(id string) kiro.TranscriptEntry {
	u := kiro.SessionUpdate{SessionUpdate: kiro.UpdateUserMessageChunk, Content: &kiro.ContentBlock{Type: kiro.ContentTypeImage, MimeType: "image/png"}}
	u.Meta.Kiro.MessageID = id
	return kiro.TranscriptEntry{Update: u, Replay: true}
}

// historyTestInfo 返回 session_info_update 条目：kind、stopReason 或 status（按 kind）与 messageId。
func historyTestInfo(kind, value, id string) kiro.TranscriptEntry {
	u := kiro.SessionUpdate{SessionUpdate: kiro.UpdateSessionInfo}
	u.Meta.Kiro.Kind, u.Meta.Kiro.MessageID = kind, id
	if kind == kiro.InfoTurnEnd {
		u.Meta.Kiro.StopReason = value
	} else {
		u.Meta.Kiro.Status = value
	}
	return kiro.TranscriptEntry{Update: u, Replay: true, SyntheticClosure: kiro.IsSyntheticClosure(u)}
}

// 覆盖：需求 17.1（N 为 Limit 与 20 中的较小值，Limit 小于 1 时为 20）。
func TestHistoryLimit(t *testing.T) {
	for limit, want := range map[int]int{-5: 20, 0: 20, 1: 1, 7: 7, 20: 20, 21: 20, 100: 20} {
		if got := historyLimit(limit); got != want {
			t.Errorf("historyLimit(%d) = %d，期望 %d", limit, got, want)
		}
	}
}

// 覆盖：需求 17.3、17.11（用户消息开始新 Turn：同一 messageId 的文本与图片、同一次插件 prompt 的内容块属于同一条消息；
// Synthetic_Closure 不开始新 Turn；正文开头没有用户消息的一段只在已到达会话开头且有可见内容时保留）。
func TestHistorySegments(t *testing.T) {
	prompt := func(block kiro.ContentBlock) kiro.TranscriptEntry {
		return kiro.TranscriptEntry{Update: kiro.SessionUpdate{SessionUpdate: kiro.UpdateUserMessageChunk, Content: &block},
			RunID: "run-1", Prompt: true}
	}
	// 0：被窗口截断的 Turn；1、2：同一条消息的文本与图片；3：回复；4、5：没有 messageId 的插件 prompt；6：合成收尾；7：新消息。
	entries := []kiro.TranscriptEntry{
		historyTestChunk(kiro.UpdateAgentMessageChunk, "a0", "窗口之前的回复"),
		historyTestChunk(kiro.UpdateUserMessageChunk, "m1", "第一条"),
		historyTestImage("m1"),
		historyTestChunk(kiro.UpdateAgentMessageChunk, "a1", "回复一"),
		prompt(kiro.TextBlock("插件消息")),
		prompt(kiro.ContentBlock{Type: kiro.ContentTypeImage, MimeType: "image/png"}),
		historyTestInfo(kiro.InfoTurnEnd, "cancelled", "x-turn-end-synthetic"),
		historyTestChunk(kiro.UpdateUserMessageChunk, "m3", "第三条"),
	}
	segs := historySegments(entries)
	want := []historySegment{{0, 1, false}, {1, 4, true}, {4, 7, true}, {7, 8, true}}
	if fmt.Sprint(segs) != fmt.Sprint(want) {
		t.Fatalf("分段 = %v，期望 %v", segs, want)
	}
	if n := historyCountTurns(entries); n != 3 {
		t.Errorf("以用户消息开头的 Turn 数 = %d，期望 3", n)
	}
	if got := historySelect(entries, segs, 20, false); len(got) != 3 || !got[0].user {
		t.Errorf("没有到达会话开头时应丢弃开头没有用户消息的一段：%v", got)
	}
	if got := historySelect(entries, segs, 20, true); len(got) != 4 {
		t.Errorf("到达会话开头时开头一段有可见内容，应保留：%v", got)
	}
	if got := historySelect(entries, segs, 2, true); fmt.Sprint(got) != fmt.Sprint(want[2:]) {
		t.Errorf("Limit 为 2 时应只保留最近的 2 个 Turn：%v", got)
	}

	d := historyEntriesData(entries[4:7])
	if d.runID != "run-1" || d.userText != "插件消息" || len(d.userBlocks) != 1 || !d.elsewhere || d.status != statusRunning {
		t.Errorf("插件 prompt 的 Turn 应带 Run_ID 与图片，以合成收尾结束时保持进行中：%+v", d)
	}
}

// 覆盖：需求 17.4（TurnID 依次取用户消息的 messageId、Run_ID 与该段第一条 messageId；OrderKey 取 turn_start 的时间，
// 没有时取用户消息的时间，为 16 位的 Unix 毫秒数）。
func TestHistoryTurnKey(t *testing.T) {
	at := time.Date(2026, 11, 29, 13, 17, 51, 883e6, time.UTC)
	ms := fmt.Sprintf("%016d", at.UnixMilli())
	cases := []struct {
		d            historyTurnData
		id, orderKey string
	}{
		{historyTurnData{userID: "u-1", runID: "run-1", startAt: at, userAt: at.Add(-35 * time.Millisecond)}, "u-1", ms},
		{historyTurnData{runID: "run-1", userAt: at}, "run-1", ms},
		{historyTurnData{fallbackID: "f-1", firstAt: at}, "turn:f-1", ms},
		{historyTurnData{}, "turn:0000000000000000", "0000000000000000"},
	}
	for i, c := range cases {
		id, key := historyTurnKey(&c.d)
		if id != c.id || key != c.orderKey {
			t.Errorf("第 %d 例：historyTurnKey = %q、%q，期望 %q、%q", i+1, id, key, c.id, c.orderKey)
		}
	}
	if got := historyOrderKey(historyTime("2026-11-29T13:17:51.883Z")); got != ms {
		t.Errorf("Kiro 的 timestamp 应解析为 %s，实际为 %s", ms, got)
	}
}

// 覆盖：需求 17.3、17.11（Turn 的状态取 turn_end 的 stopReason，没有时取 turn_completion 的 status；以合成收尾结束时保持
// 进行中；工具按 toolCallId 合并，合成的工具失败结果不覆盖之前的状态）。
func TestHistoryEntriesStatus(t *testing.T) {
	user := historyTestChunk(kiro.UpdateUserMessageChunk, "u", "问题")
	cases := []struct {
		name  string
		extra []kiro.TranscriptEntry
		want  string
	}{
		{"end_turn", []kiro.TranscriptEntry{historyTestInfo(kiro.InfoTurnEnd, kiro.StopReasonEndTurn, "e-turn-end")}, statusCompleted},
		{"cancelled", []kiro.TranscriptEntry{historyTestInfo(kiro.InfoTurnEnd, kiro.StopReasonCancelled, "e-turn-end")}, statusInterrupted},
		{"refusal", []kiro.TranscriptEntry{historyTestInfo(kiro.InfoTurnEnd, kiro.StopReasonRefusal, "e-turn-end")}, statusFailed},
		{"turn_completion aborted", []kiro.TranscriptEntry{historyTestInfo(kiro.InfoTurnCompletion, "aborted", "e-usage")}, statusInterrupted},
		{"turn_completion failed", []kiro.TranscriptEntry{historyTestInfo(kiro.InfoTurnCompletion, "failed", "e-usage")}, statusFailed},
		{"没有结束标记", nil, statusCompleted},
		{"合成收尾", []kiro.TranscriptEntry{historyTestInfo(kiro.InfoTurnEnd, kiro.StopReasonCancelled, "s-e-turn-end-synthetic")}, statusRunning},
	}
	for _, c := range cases {
		d := historyEntriesData(append([]kiro.TranscriptEntry{user}, c.extra...))
		if d.status != c.want {
			t.Errorf("%s：状态 = %q，期望 %q", c.name, d.status, c.want)
		}
	}

	call := kiro.SessionUpdate{SessionUpdate: kiro.UpdateToolCall, ToolCallID: "tc-1", Title: "运行命令", Kind: "execute", Status: "pending"}
	done := kiro.SessionUpdate{SessionUpdate: kiro.UpdateToolCallUpdate, ToolCallID: "tc-1", Status: "completed",
		ToolContent: []kiro.ToolCallContent{{Type: "content", Content: &kiro.ContentBlock{Type: kiro.ContentTypeText, Text: "hello"}}}}
	other := kiro.SessionUpdate{SessionUpdate: kiro.UpdateToolCall, ToolCallID: "tc-2", Title: "第二个工具", Status: "in_progress"}
	fake := kiro.SessionUpdate{SessionUpdate: kiro.UpdateToolCallUpdate, ToolCallID: "tc-2", Status: "failed"}
	fake.Meta.Kiro.MessageID = "toolu-2-result-synthetic"
	d := historyEntriesData([]kiro.TranscriptEntry{user, {Update: call}, {Update: other}, {Update: done},
		{Update: fake, SyntheticClosure: true}})
	turn := historyBuildTurn(&d, "u", "0")
	steps := turn.Messages[1].Progress.Steps
	if len(steps) != 2 || steps[0].CallID != "tc-1" || steps[0].Title != "运行命令" || steps[0].Status != statusCompleted ||
		steps[0].Detail != "hello" || steps[1].Status != statusRunning || turn.Messages[1].Status != statusRunning {
		t.Errorf("工具步骤合并不正确：%+v", steps)
	}
}

// 覆盖：需求 17.7、17.8（会话不存在、方法未公布与插件正在关闭时不可重试；会话正被其他 Kiro 客户端使用、超时等可重试）。
func TestHistoryRetryable(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{errSessionNotFound("sess_x"), false},
		{&kiro.NotAdvertisedError{Method: kiro.MethodKiroSessionHistory}, false},
		{kiro.ErrSessionManagerClosed, false},
		{&kiro.SessionHeldElsewhereError{Holder: "Kiro IDE"}, true},
		{context.DeadlineExceeded, true},
		{kiro.ErrLoadTimeout, true},
	}
	for _, c := range cases {
		if got := historyRetryable(c.err); got != c.want {
			t.Errorf("historyRetryable(%v) = %v，期望 %v", c.err, got, c.want)
		}
	}
}

// 覆盖：需求 6.4（Hub 的单行上限为 2 MiB：工具步骤过多时从最早的开始省略，记下 omitted_count；小的 Turn 不截断、不编码）。
func TestHistoryFitBudget(t *testing.T) {
	small := pluginbridge.HistoryStreamEvent{Type: historyEventTurn, Turn: &pluginbridge.HistoryTurn{TurnID: "t", Messages: []pluginbridge.HistoryMessage{
		{ID: "u", Role: historyRoleUser, Content: "短消息"}}}}
	if _, trimmed := historyFit(historyTestStreamID, &small); trimmed || small.Turn.Messages[0].Content != "短消息" {
		t.Errorf("小的 Turn 不应截断：%+v", small.Turn.Messages[0])
	}

	const steps = 30000
	progress := &pluginbridge.HistoryProgress{Status: statusCompleted}
	for i := 0; i < steps; i++ {
		id := fmt.Sprintf("call-%05d", i)
		progress.Steps = append(progress.Steps, pluginbridge.HistoryProgressStep{ID: id, Kind: historyStepKindTool, CallID: id,
			Title: "工具", Detail: "ok", Status: statusCompleted})
	}
	ev := pluginbridge.HistoryStreamEvent{Type: historyEventTurn, Turn: &pluginbridge.HistoryTurn{TurnID: "t", Messages: []pluginbridge.HistoryMessage{
		{ID: "u", Role: historyRoleUser, Content: "问题"},
		{ID: "a", Role: historyRoleAssistant, Content: strings.Repeat("回复", 1000), Progress: progress},
	}}}
	size, trimmed := historyFit(historyTestStreamID, &ev)
	if _, ok := historyEncodedSize(historyTestStreamID, ev); !trimmed || !ok || size >= historyEventBudget {
		t.Fatalf("过大的 Turn 应截到 %d 字节以内，实际 %d 字节（trimmed=%v）", historyEventBudget, size, trimmed)
	}
	assistant := ev.Turn.Messages[1]
	kept := assistant.Progress.Steps
	omitted, _ := assistant.Metadata[historyMetaOmitted].(int)
	if len(kept) == 0 || len(kept)+omitted != steps || kept[len(kept)-1].ID != fmt.Sprintf("call-%05d", steps-1) ||
		assistant.Metadata[historyMetaTruncated] != true {
		t.Errorf("应保留最近的工具步骤并记下省略数：保留 %d 个、省略 %d 个，metadata %v", len(kept), omitted, assistant.Metadata)
	}
	if ev.Turn.Messages[0].Content != "问题" {
		t.Errorf("短的用户消息不应截断：%q", ev.Turn.Messages[0].Content)
	}
}
