package adapter

// 本文件测试 adapter.verifyVisibility（任务 20.2；需求 9.7、9.8、10.11、17.10；设计 History Reading）。正文读取本身见
// body_read_test.go。测试辅助以 sendTest 开头（与 send_unit_test.go 共用）。

import (
	"strings"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// sendTestHistorySession 是一致性场景中有 21 个历史 Turn 的会话 S1：replayLimit 为 200 时回放只到第 7 轮，更早的内容要用
// _kiro/session/history 向前翻页。用户消息为“历史第 N 轮：用户消息”，助手回复为“历史第 N 轮：助手回复”，思考为
// “历史第 N 轮：思考内容-不应外显”。
const sendTestHistorySession = "sess_c0f00001-0000-4000-8000-000000000001"

// sendTestHistoryCalls 返回 Fake 收到的、会话 sessionID 的 _kiro/session/history 请求数。
func sendTestHistoryCalls(h *harness, sessionID string) int {
	return len(h.callsFor(kiro.MethodKiroSessionHistory, sessionID))
}

// 覆盖：需求 10.11（只在会话中存在包含标记的用户消息时 Visible 为 true：助手回复与思考中的文本不算）、需求 17.10（会话未
// 打开时以 replayLimit 加载，回放中找到标记就不再翻页，找不到时以非空游标调用 _kiro/session/history 向前翻页，直到找到或
// 读到会话开头）、需求 9.7（读完之后会话立即关闭）；标记为空时返回参数错误，不调用 Kiro CLI
func TestSendVerifyVisibilityMarkers(t *testing.T) {
	h := harnessNew(t, harnessConformanceScenario(t))
	native := h.native(sendTestHistorySession)
	for _, c := range []struct {
		name    string
		marker  string
		visible bool
		paging  bool
	}{
		{"最近一轮的用户消息（回放中即可找到）", "历史第 21 轮：用户消息", true, false},
		{"第一轮的用户消息（需要向前翻页）", "历史第 1 轮：用户消息", true, true},
		{"只出现在助手回复中", "历史第 1 轮：助手回复", false, true},
		{"只出现在思考中", "思考内容-不应外显", false, true},
		{"从未发送过", "从未发送过的标记-5d1c", false, true},
	} {
		before := sendTestHistoryCalls(h, sendTestHistorySession)
		res, err := h.a.VerifyVisibility(h.reqCtx(), native, c.marker)
		if err != nil {
			t.Fatalf("%s：verifyVisibility 应成功，实际为 %v", c.name, err)
		}
		if res.Visible != c.visible || res.Marker != c.marker || res.CheckedAt.IsZero() {
			t.Fatalf("%s：Visible 应为 %v，实际为 %+v", c.name, c.visible, res)
		}
		if c.visible && (res.Evidence == "" || strings.Contains(res.Evidence, c.marker)) {
			t.Errorf("%s：Evidence 应说明找到的用户消息且不含正文，实际为 %q", c.name, res.Evidence)
		}
		if !c.visible && res.FailureReason != sendVisibilityNotFound {
			t.Errorf("%s：读完整个会话仍没有找到时 FailureReason 应为 %q，实际为 %q", c.name, sendVisibilityNotFound, res.FailureReason)
		}
		if paged := sendTestHistoryCalls(h, sendTestHistorySession) > before; paged != c.paging {
			t.Errorf("%s：是否向前翻页应为 %v，实际为 %v", c.name, c.paging, paged)
		}
		if h.sm.IsOpen(sendTestHistorySession) {
			t.Fatalf("%s：verifyVisibility 返回时会话应已关闭", c.name)
		}
		h.waitReleased(sendTestHistorySession)
	}
	for _, r := range h.callsFor(kiro.MethodKiroSessionHistory, sendTestHistorySession) {
		if strings.Contains(string(r.Params), `"beforeMessageId":""`) || !strings.Contains(string(r.Params), `"beforeMessageId"`) {
			t.Fatalf("_kiro/session/history 必须带非空的 beforeMessageId，实际为 %s", r.Params)
		}
	}

	mark := h.mark()
	if _, err := h.a.VerifyVisibility(h.reqCtx(), native, "  "); err == nil || !strings.HasPrefix(err.Error(), "参数错误") {
		t.Fatalf("标记为空时应返回参数错误，实际为 %v", err)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Fatalf("标记为空时不应向 Kiro CLI 发请求，Fake 收到了 %v", sendTestMethods(reqs))
	}
}

// 覆盖：需求 10.11（插件刚发出的消息：会话有 Active_Turn 时用缓存的正文找到含标记的用户消息；Turn 结束、会话关闭之后，
// 重新加载的回放中同样能找到，助手回复中的文本不算）、需求 9.8（会话有插件发起的 Active_Turn 时不重复加载，读取之后也
// 不关闭）、需求 9.7
func TestSendVerifyVisibilityOpenSession(t *testing.T) {
	h := harnessNew(t, sendTestScenario(sendTestSession))
	const marker = "可见性标记-open-7f3a"
	receipt, err := sendTestCall(h, sendTestSession, harnessMessage(sendTestGated+" "+marker))
	if err != nil || !receipt.Visible {
		t.Fatalf("send 应成功并受理，实际为 %+v、%v", receipt, err)
	}
	loads := len(h.callsFor(kiro.MethodSessionLoad, sendTestSession))
	res, err := h.a.VerifyVisibility(h.reqCtx(), h.native(sendTestSession), marker)
	if err != nil || !res.Visible {
		t.Fatalf("会话中有刚发出的含标记的用户消息时 Visible 应为 true，实际为 %+v、%v", res, err)
	}
	if got := len(h.callsFor(kiro.MethodSessionLoad, sendTestSession)); got != loads {
		t.Fatalf("会话有 Active_Turn 时不应重复加载，session/load 从 %d 次变为 %d 次", loads, got)
	}
	if !h.sm.IsOpen(sendTestSession) || len(h.callsFor(kiro.MethodSessionClose, sendTestSession)) > 0 {
		t.Fatal("会话有 Active_Turn 时读取之后不应关闭会话")
	}

	h.world.OpenGate(sendTestGate)
	h.waitTurn(sendTestTurn(t, h, receipt))
	h.waitReleased(sendTestSession)
	for _, c := range []struct {
		marker  string
		visible bool
	}{{marker, true}, {"闸门之后的回复", false}} {
		res, err := h.a.VerifyVisibility(h.reqCtx(), h.native(sendTestSession), c.marker)
		if err != nil || res.Visible != c.visible {
			t.Fatalf("会话关闭之后校验 %q：Visible 应为 %v，实际为 %+v、%v", c.marker, c.visible, res, err)
		}
		if h.sm.IsOpen(sendTestSession) {
			t.Fatal("为校验而加载的会话在读完之后应关闭")
		}
	}
	if got := len(h.callsFor(kiro.MethodSessionLoad, sendTestSession)); got != loads+2 {
		t.Fatalf("会话关闭之后每次校验都应重新加载，session/load 应为 %d 次，实际为 %d 次", loads+2, got)
	}
	h.waitReleased(sendTestSession)
}

// 覆盖：需求 10.11 与设计 History Reading（翻页接近期限时停止，返回 Visible 为 false 与说明，不返回错误、不等待迟到的
// 历史页）、需求 9.7（期限内没读完同样释放计数并关闭会话）
func TestSendVerifyVisibilityStopsNearDeadline(t *testing.T) {
	sc := harnessConformanceScenario(t)
	sc.Faults = append(sc.Faults, fakeacp.Fault{Method: kiro.MethodKiroSessionHistory, DelayMs: 5000})
	h := harnessNew(t, sc, harnessConfig(func(c *Config) { c.ResponseDeadline = 800 * time.Millisecond }))
	start := time.Now()
	res, err := h.a.VerifyVisibility(h.reqCtx(), h.native(sendTestHistorySession), "历史第 1 轮：用户消息")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("期限内没有读完时应返回 Visible 为 false 的结果而不是错误，实际为 %v", err)
	}
	if res.Visible || !strings.HasPrefix(res.FailureReason, sendVisibilityDeadline) {
		t.Fatalf("期限内没有读完时 Visible 应为 false 并说明原因，实际为 %+v", res)
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("verifyVisibility 应在期限附近返回，不等待迟到的历史页，实际耗时 %v", elapsed)
	}
	h.waitReleased(sendTestHistorySession)
}
