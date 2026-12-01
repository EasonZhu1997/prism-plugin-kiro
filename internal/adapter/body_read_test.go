package adapter

// 本文件测试会话正文的读取 readSessionBody（任务 20.2；需求 9.7、9.8、11.7、17.10、17.11；设计 History Reading 与检查点 6
// 的 D8）。以进程内的 Fake_ACP_Agent 为后端，用 Fake 的记录断言加载、翻页的游标与关闭的先后顺序。测试辅助以 bodyTest 开头。

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	// bodyTestS1 是一致性场景中有 21 个历史 Turn 的会话：每个 Turn 14 行，加上开头的元数据行共 295 行。
	bodyTestS1 = "sess_c0f00001-0000-4000-8000-000000000001"
	// bodyTestSession 是 bodyTestScenario 的会话：3 个历史 Turn（第 1 轮带图片），每个 Turn 5 行。
	bodyTestSession = "sess_body-test-1"
	// bodyTestRunning 是被其他客户端占用、且有其他客户端进行中 Turn 的会话：加载的回放末尾带 Synthetic_Closure。
	bodyTestRunning = "sess_body-test-running"
	bodyTestGate    = "body-test-gate"
	bodyTestGated   = "[闸门]"
)

// bodyTestScenario 返回 bodyTestSession 的场景：prompt 含 bodyTestGated 时受理之后停在闸门 bodyTestGate 处。
func bodyTestScenario() *fakeacp.Scenario {
	sc := harnessSessionScenario(bodyTestSession)
	for i := 1; i <= 3; i++ {
		user := &fakeacp.UserSpec{Text: fmt.Sprintf("正文第 %d 轮", i)}
		if i == 1 {
			user.Images = []fakeacp.ImageSpec{{MimeType: "image/png"}}
		}
		sc.Sessions[0].Turns = append(sc.Sessions[0].Turns, fakeacp.TurnSpec{User: user,
			Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: fmt.Sprintf("第 %d 轮的回复", i)}}})
	}
	sc.Prompt.Rules = []fakeacp.PromptRule{{TextContains: bodyTestGated, Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{
		{Type: fakeacp.StepGate, Name: bodyTestGate},
		{Type: fakeacp.StepMessage, Text: "闸门之后的回复"},
	}}}}
	return sc
}

// bodyTestS1Texts 返回 S1 第 from 轮到第 to 轮的用户消息文本。
func bodyTestS1Texts(from, to int) []string {
	var out []string
	for i := from; i <= to; i++ {
		out = append(out, fmt.Sprintf("历史第 %d 轮：用户消息", i))
	}
	return out
}

// bodyTestUserTexts 返回正文中各条用户消息的文本（同一条消息的文本片段拼接），按先后顺序：相邻且 messageId 相同的
// user_message_chunk，或同一次插件 prompt 的内容块，算作一条消息。
func bodyTestUserTexts(entries []kiro.TranscriptEntry) []string {
	out := []string{}
	key, inMessage := "", false
	for _, e := range entries {
		if e.Update.SessionUpdate != kiro.UpdateUserMessageChunk {
			inMessage = false
			continue
		}
		k := "message:" + e.Update.Meta.Kiro.MessageID
		if e.Prompt {
			k = "run:" + e.RunID
		}
		if !inMessage || k != key {
			out = append(out, "")
			key, inMessage = k, true
		}
		if c := e.Update.Content; c != nil && c.Type == kiro.ContentTypeText {
			out[len(out)-1] += c.Text
		}
	}
	return out
}

// bodyTestImages 返回正文中图片内容块的数量，以及其中仍带 base64 数据的数量。
func bodyTestImages(entries []kiro.TranscriptEntry) (images, withData int) {
	for _, e := range entries {
		if c := e.Update.Content; c != nil && c.Type == kiro.ContentTypeImage {
			images++
			if c.Data != "" || c.MimeType == "" {
				withData++
			}
		}
	}
	return images, withData
}

// bodyTestPage 是 Fake 记录的一次 _kiro/session/history 调用及其响应。
type bodyTestPage struct {
	seq     int64
	before  string
	limit   int
	hasMore bool
	oldest  string
	updates int
}

// bodyTestPages 返回序号大于 mark、会话 sessionID 的 _kiro/session/history 调用，按先后顺序。
func bodyTestPages(t *testing.T, h *harness, sessionID string, mark int64) []bodyTestPage {
	t.Helper()
	log := h.log()
	var out []bodyTestPage
	for _, r := range log.Calls(kiro.MethodKiroSessionHistory) {
		if r.Seq <= mark || r.SessionID != sessionID {
			continue
		}
		var p struct {
			Before string `json:"beforeMessageId"`
			Limit  int    `json:"limit"`
		}
		if err := json.Unmarshal(r.Params, &p); err != nil {
			t.Fatalf("解析 _kiro/session/history 的参数失败：%v", err)
		}
		page := bodyTestPage{seq: r.Seq, before: p.Before, limit: p.Limit}
		if resp, ok := log.ResponseTo(r); ok {
			var res struct {
				Updates []json.RawMessage `json:"updates"`
				HasMore bool              `json:"hasMore"`
				Oldest  string            `json:"oldestLoadedMessageId"`
			}
			if err := json.Unmarshal(resp.Result, &res); err != nil {
				t.Fatalf("解析 _kiro/session/history 的响应失败：%v", err)
			}
			page.hasMore, page.oldest, page.updates = res.HasMore, res.Oldest, len(res.Updates)
		}
		out = append(out, page)
	}
	return out
}

// bodyTestLoad 返回序号大于 mark、会话 sessionID 的 session/load 调用，以及它的响应中 replayWindow 的游标（没有时为空）。
func bodyTestLoad(t *testing.T, h *harness, sessionID string, mark int64) (fakeacp.Record, string) {
	t.Helper()
	log := h.log()
	var loads []fakeacp.Record
	for _, r := range log.Calls(kiro.MethodSessionLoad) {
		if r.Seq > mark && r.SessionID == sessionID {
			loads = append(loads, r)
		}
	}
	if len(loads) != 1 {
		t.Fatalf("会话未打开时读取正文应恰好加载一次，实际 %d 次", len(loads))
	}
	resp, ok := log.ResponseTo(loads[0])
	if !ok {
		t.Fatal("没有找到 session/load 的响应")
	}
	var res struct {
		Meta struct {
			ReplayWindow *kiro.ReplayWindow `json:"replayWindow"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("解析 session/load 的响应失败：%v", err)
	}
	if res.Meta.ReplayWindow == nil {
		return loads[0], ""
	}
	return loads[0], res.Meta.ReplayWindow.OldestLoadedMessageID
}

// bodyTestCheckChain 断言翻页的游标依次衔接：第一页以 first 为 beforeMessageId，之后每页以上一页的 oldestLoadedMessageId
// 为 beforeMessageId，游标都不为空，limit 都为 limit。
func bodyTestCheckChain(t *testing.T, pages []bodyTestPage, first string, limit int) {
	t.Helper()
	want := first
	for i, p := range pages {
		if p.before == "" || p.before != want || p.limit != limit {
			t.Fatalf("第 %d 页应以 %q 为游标、limit 为 %d，实际为 %+v", i+1, want, limit, p)
		}
		want = p.oldest
	}
}

// 覆盖：需求 17.10（会话未打开时以 replayLimit 加载，取得 replayWindow 游标，再以非空 beforeMessageId 调用
// _kiro/session/history 向前翻页直到 hasMore 为 false：S1 的 21 个 Turn 需要翻页才能读满）、需求 9.7（读完立即
// session/close，关闭在最后一页之后）、需求 11.7（回放中的图片删去 base64 数据）；会话不在 session/list 中时返回
// control_target_stale:，不加载会话
func TestBodyReadsClosedSessionWithHistory(t *testing.T) {
	h := harnessNew(t, harnessConformanceScenario(t))
	mark := h.mark()
	body, err := h.a.readSessionBody(h.reqCtx(), bodyTestS1, nil)
	if err != nil {
		t.Fatalf("读取会话正文失败：%v", err)
	}
	if !body.Complete || body.WasOpen {
		t.Fatalf("读到会话开头时 Complete 应为 true、未打开的会话 WasOpen 应为 false，实际为 %v、%v", body.Complete, body.WasOpen)
	}
	if got, want := bodyTestUserTexts(body.Entries), bodyTestS1Texts(1, 21); !slices.Equal(got, want) {
		t.Fatalf("应按从旧到新读到 21 条用户消息，实际为 %v", got)
	}
	for _, e := range body.Entries {
		if e.Update.SessionUpdate == kiro.UpdateUserMessageChunk && !e.Replay {
			t.Fatalf("回放与翻页得到的条目应标为 Replay：%+v", e)
		}
	}
	if images, withData := bodyTestImages(body.Entries); images == 0 || withData > 0 {
		t.Fatalf("第 21 轮的图片应保留类型并删去数据，实际图片 %d 个、其中带数据或缺类型 %d 个", images, withData)
	}

	load, window := bodyTestLoad(t, h, bodyTestS1, mark)
	var lp struct {
		Meta struct {
			Kiro struct {
				ReplayLimit int `json:"replayLimit"`
			} `json:"kiro"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(load.Params, &lp); err != nil || lp.Meta.Kiro.ReplayLimit != kiro.DefaultReplayLimit || window == "" {
		t.Fatalf("应以 replayLimit %d 加载并得到 replayWindow 游标，实际参数 %s、游标 %q", kiro.DefaultReplayLimit, load.Params, window)
	}
	pages := bodyTestPages(t, h, bodyTestS1, mark)
	bodyTestCheckChain(t, pages, window, kiro.DefaultReplayLimit)
	if len(pages) != 1 || pages[0].hasMore {
		t.Fatalf("replayLimit 200 时应恰好翻一页、该页 hasMore 为 false，实际为 %+v", pages)
	}
	if h.sm.IsOpen(bodyTestS1) {
		t.Fatal("readSessionBody 返回时会话应已关闭")
	}
	closes := h.callsFor(kiro.MethodSessionClose, bodyTestS1)
	if len(closes) != 1 || closes[0].Seq < pages[0].seq || load.Seq > pages[0].seq {
		t.Fatalf("应依次加载、翻页、关闭会话，实际 session/close %d 次", len(closes))
	}
	h.waitReleased(bodyTestS1)

	mark = h.mark()
	if _, err := h.a.readSessionBody(h.reqCtx(), "sess_body-missing", nil); !isStaleTarget(err) {
		t.Fatalf("会话不在会话列表中时应返回 control_target_stale:，实际为 %v", err)
	}
	if got := sendTestMethods(h.requestsSince(mark), kiro.MethodSessionLoad, kiro.MethodKiroSessionHistory); len(got) > 0 {
		t.Fatalf("会话不存在时不应加载或翻页，Fake 收到了 %v", got)
	}
}

// 覆盖：需求 17.10（翻页直到 enough 满足即停止，不多读；enough 为 nil 时一直翻到 hasMore 为 false，游标依次取上一页的
// oldestLoadedMessageId，从不为空）、需求 9.7（每次读取之后都关闭会话）
func TestBodyPagesUntilEnoughOrStart(t *testing.T) {
	h := harnessNew(t, harnessConformanceScenario(t),
		harnessSessionConfig(func(c *kiro.SessionManagerConfig) { c.ReplayLimit = 14 }),
		harnessConfig(func(c *Config) { c.HistoryPageLimit = 28 }))

	mark := h.mark()
	var seen []int
	body, err := h.a.readSessionBody(h.reqCtx(), bodyTestS1, func(entries []kiro.TranscriptEntry) bool {
		n := len(bodyTestUserTexts(entries))
		seen = append(seen, n)
		return n >= 3
	})
	if err != nil {
		t.Fatalf("读取会话正文失败：%v", err)
	}
	if body.Complete || !slices.Equal(seen, []int{1, 3}) {
		t.Fatalf("回放只有 1 个 Turn，翻一页（2 个 Turn）后 enough 满足即应停止，实际 enough 看到 %v、Complete %v", seen, body.Complete)
	}
	if got, want := bodyTestUserTexts(body.Entries), bodyTestS1Texts(19, 21); !slices.Equal(got, want) {
		t.Fatalf("应读到最近 3 轮的用户消息，实际为 %v", got)
	}
	_, window := bodyTestLoad(t, h, bodyTestS1, mark)
	pages := bodyTestPages(t, h, bodyTestS1, mark)
	bodyTestCheckChain(t, pages, window, 28)
	if len(pages) != 1 {
		t.Fatalf("enough 满足之后不应继续翻页，实际翻了 %d 页", len(pages))
	}
	h.waitReleased(bodyTestS1)

	mark = h.mark()
	body, err = h.a.readSessionBody(h.reqCtx(), bodyTestS1, nil)
	if err != nil || !body.Complete {
		t.Fatalf("enough 为 nil 时应读到会话开头，实际为 Complete %v、%v", body.Complete, err)
	}
	if got, want := bodyTestUserTexts(body.Entries), bodyTestS1Texts(1, 21); !slices.Equal(got, want) {
		t.Fatalf("应按从旧到新读到 21 条用户消息，实际为 %v", got)
	}
	_, window = bodyTestLoad(t, h, bodyTestS1, mark)
	pages = bodyTestPages(t, h, bodyTestS1, mark)
	bodyTestCheckChain(t, pages, window, 28)
	// 回放之外的 20 个 Turn 每页 2 个，共 10 页；最后一页（以第 1 轮的用户消息为游标）只剩元数据行，hasMore 为 false。
	if len(pages) != 11 || pages[len(pages)-1].hasMore || pages[len(pages)-1].updates != 0 {
		t.Fatalf("应翻 11 页、最后一页为空且 hasMore 为 false，实际为 %+v", pages)
	}
	h.waitReleased(bodyTestS1)
}

// 覆盖：需求 9.8（会话有插件发起的 Active_Turn 时不重复加载，用缓存的回放与实时内容，读取之后也不关闭会话）、需求
// 17.10（缓存的回放不够时以 replayWindow 游标向前翻页）、需求 11.7（历史页中的图片删去 base64 数据）、需求 9.6（Turn
// 结束之后会话关闭）
func TestBodyUsesOpenSessionTranscript(t *testing.T) {
	h := harnessNew(t, bodyTestScenario(),
		harnessSessionConfig(func(c *kiro.SessionManagerConfig) { c.ReplayLimit = 5 }),
		harnessConfig(func(c *Config) { c.HistoryPageLimit = 5 }))
	text := bodyTestGated + " 进行中的消息"
	turn := h.prompt(bodyTestSession, text)
	_, window := bodyTestLoad(t, h, bodyTestSession, 0) // 发起 Turn 时的加载
	mark := h.mark()
	body, err := h.a.readSessionBody(h.reqCtx(), bodyTestSession, nil)
	if err != nil {
		t.Fatalf("读取会话正文失败：%v", err)
	}
	if !body.WasOpen || !body.Complete {
		t.Fatalf("会话已打开时 WasOpen 应为 true，翻页之后 Complete 应为 true，实际为 %v、%v", body.WasOpen, body.Complete)
	}
	want := []string{"正文第 1 轮", "正文第 2 轮", "正文第 3 轮", text}
	if got := bodyTestUserTexts(body.Entries); !slices.Equal(got, want) {
		t.Fatalf("应读到翻页的历史、缓存的回放与插件发出的 prompt，实际为 %v", got)
	}
	if !slices.ContainsFunc(body.Entries, func(e kiro.TranscriptEntry) bool { return e.Prompt && e.RunID == turn.RunID() }) {
		t.Fatal("正文应包含插件为当前 Turn 发出的 prompt 条目")
	}
	if images, withData := bodyTestImages(body.Entries); images != 1 || withData > 0 {
		t.Fatalf("第 1 轮的图片应保留类型并删去数据，实际图片 %d 个、其中带数据或缺类型 %d 个", images, withData)
	}
	if got := sendTestMethods(h.requestsSince(mark), kiro.MethodSessionLoad, kiro.MethodSessionClose); len(got) > 0 {
		t.Fatalf("会话有 Active_Turn 时读取不应加载或关闭会话，Fake 收到了 %v", got)
	}
	pages := bodyTestPages(t, h, bodyTestSession, mark)
	if len(pages) != 3 || window == "" {
		t.Fatalf("缓存的回放只有最后一轮，应以加载时的 replayWindow 游标翻 3 页读到会话开头，实际游标 %q、%+v", window, pages)
	}
	bodyTestCheckChain(t, pages, window, 5)
	if !h.sm.IsOpen(bodyTestSession) || h.sm.Usage(bodyTestSession) != 1 {
		t.Fatalf("读取之后会话应保持打开、只剩 Turn 的计数，实际打开 %v、计数 %d", h.sm.IsOpen(bodyTestSession), h.sm.Usage(bodyTestSession))
	}

	h.world.OpenGate(bodyTestGate)
	h.waitTurn(turn)
	h.waitReleased(bodyTestSession)
}

// 覆盖：需求 17.11（其他客户端的 Turn 进行中时加载，回放末尾的 Synthetic_Closure——合成的工具失败结果与 boundarySource
// 为 recovered 的 turn_end——标注为 SyntheticClosure，其余条目不标注）、需求 9.7
func TestBodyFlagsSyntheticClosure(t *testing.T) {
	sc := &fakeacp.Scenario{Sessions: []fakeacp.SessionSpec{{
		SessionID: bodyTestRunning, Cwd: "/workspace/body-running", Title: "其他客户端进行中的会话",
		HeldBy: &fakeacp.HolderSpec{Name: "Kiro IDE"},
		Turns: []fakeacp.TurnSpec{{User: &fakeacp.UserSpec{Text: "已完成的消息"},
			Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "已完成的回复"}}}},
		RunningTurn: &fakeacp.TurnSpec{User: &fakeacp.UserSpec{Text: "进行中的消息"},
			Steps: []fakeacp.Step{{Type: fakeacp.StepTool, Title: "运行测试", Command: "npm test"}}},
	}}}
	h := harnessNew(t, sc)
	body, err := h.a.readSessionBody(h.reqCtx(), bodyTestRunning, nil)
	if err != nil || !body.Complete {
		t.Fatalf("读取会话正文失败：Complete %v、%v", body.Complete, err)
	}
	if got, want := bodyTestUserTexts(body.Entries), []string{"已完成的消息", "进行中的消息"}; !slices.Equal(got, want) {
		t.Fatalf("应读到两条用户消息，实际为 %v", got)
	}
	flagged, toolResult, turnEnd := 0, false, false
	for _, e := range body.Entries {
		k := e.Update.Meta.Kiro
		synthetic := k.BoundarySource == kiro.BoundaryRecovered || strings.HasSuffix(k.MessageID, "-synthetic")
		if e.SyntheticClosure != synthetic {
			t.Fatalf("SyntheticClosure 的标注应与合成收尾一致，实际 %v：%+v", e.SyntheticClosure, e.Update)
		}
		if !e.SyntheticClosure {
			continue
		}
		flagged++
		toolResult = toolResult || e.Update.SessionUpdate == kiro.UpdateToolCallUpdate
		turnEnd = turnEnd || e.Update.InfoKind() == kiro.InfoTurnEnd
	}
	if flagged == 0 || !toolResult || !turnEnd {
		t.Fatalf("回放末尾应有标注的合成工具结果与 turn_end，实际标注 %d 条（工具结果 %v、turn_end %v）", flagged, toolResult, turnEnd)
	}
	h.waitReleased(bodyTestRunning)
}
