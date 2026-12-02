package adapter

// Feature: prism-plugin-kiro, Property 26: 草稿启动幂等与 draft_stale
//
// 覆盖：需求 12.9、12.10
//
// 随机生成对同一草稿的一串操作：以相同或不同的首条消息（正文变了、PrismMessageID 变了）反复调用 startDraftWithMessage，
// 穿插在注入的时钟上推进随机时长（含恰为 30 分钟与超出 1 毫秒的边界），另有对不存在草稿的调用。每一步按规则预测结果：
//   - 草稿创建超过 30 分钟（无论是否已开始）、不存在，或已用另一条首条消息开始：返回含 draft_stale 的错误，不向 Kiro CLI 发请求；
//   - 首次有效调用：新建一个会话并发送首条消息，受理后 Visible 为 true；
//   - 以相同的 DraftID 与 PrismMessageID（同一条首条消息）重复调用：返回同一个会话与同一个 Run_ID，不再创建会话、不重发 prompt。
// 结束时整个 Fake 中 session/new 与 session/prompt 都至多一次。

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const propCIdemSession = "sess_propc-idempotent"

// propCIdemOp 是一步操作：推进时钟，或以某条首条消息调用 startDraftWithMessage（draftID 为空表示使用测试的草稿）。
type propCIdemOp struct {
	advanceTo time.Duration // 大于 0 时把时钟推进到草稿打开之后的这一时刻（已经更晚时不动）
	message   int           // 0 为原消息，1 为正文变了（同一 PrismMessageID），2 为 PrismMessageID 变了（同一正文）
	unknown   bool          // 使用不存在的 DraftID
}

func propCGenIdemOps(r *rand.Rand) []propCIdemOp {
	// 时钟推进到草稿打开之后的这些时刻（距有效期上限的边界各一个）。
	targets := []time.Duration{time.Second, time.Minute, 10 * time.Minute, 29 * time.Minute, DefaultDraftTTL - time.Millisecond,
		DefaultDraftTTL, DefaultDraftTTL + time.Millisecond, 31 * time.Minute}
	n := 2 + r.Intn(6)
	ops := make([]propCIdemOp, 0, n)
	for i := 0; i < n; i++ {
		switch r.Intn(5) {
		case 0, 1:
			ops = append(ops, propCIdemOp{advanceTo: propCPick(r, targets)})
		case 2:
			ops = append(ops, propCIdemOp{message: 1 + r.Intn(2)})
		case 3:
			ops = append(ops, propCIdemOp{unknown: true})
		default:
			ops = append(ops, propCIdemOp{})
		}
	}
	return ops
}

func TestPropCDraftStartIdempotentAndStale(t *testing.T) {
	propCCheck(t, 1026, func(t *testing.T, r *rand.Rand) {
		h := harnessNew(t, harnessSessionScenario(propCIdemSession), harnessManualClock())
		cwd := t.TempDir()
		const draftID = "draft_propc_idem"
		draftTestOpen(t, h, draftID, cwd)
		base := harnessMessage(propCText(r, 1, 40))

		sameMessage := func(a, b pluginbridge.InboundMessage) bool {
			return a.PrismMessageID == b.PrismMessageID && a.Text == b.Text
		}
		var (
			startedMsg  pluginbridge.InboundMessage // 首次成功时的首条消息
			elapsed     time.Duration               // 草稿打开之后经过的时间
			started     bool
			firstResult pluginbridge.StartSessionWithMessageResult
		)
		for i, op := range propCGenIdemOps(r) {
			if op.advanceTo > 0 {
				if op.advanceTo > elapsed {
					h.manual.Advance(op.advanceTo - elapsed)
					elapsed = op.advanceTo
				}
				continue
			}
			msg := base
			switch op.message {
			case 1:
				msg.Text = base.Text + "（改）"
			case 2:
				msg.PrismMessageID = base.PrismMessageID + "-other"
			}
			id := draftID
			if op.unknown {
				id = "draft_propc_unknown"
			}
			where := func() string {
				return fmt.Sprintf("第 %d 步（已过 %v，已开始 %v）", i+1, elapsed, started)
			}

			mark := h.mark()
			res, err := draftTestStartDraft(h, id, cwd, msg)
			switch {
			case op.unknown || elapsed > DefaultDraftTTL || (started && !sameMessage(msg, startedMsg)):
				if !isDraftStale(err) {
					t.Fatalf("%s：应返回含 draft_stale 的错误，实际为 %v", where(), err)
				}
				if reqs := h.requestsSince(mark); len(reqs) > 0 {
					t.Fatalf("%s：draft_stale 不应向 Kiro CLI 发请求，Fake 收到了 %v", where(), draftTestMethods(reqs))
				}
			case started:
				if err != nil || res.Session.NativeSessionID != firstResult.Session.NativeSessionID ||
					res.Receipt.NativeMessageID != firstResult.Receipt.NativeMessageID || !res.Receipt.Visible {
					t.Fatalf("%s：重复调用应复用已建会话与已发消息，实际为 %+v、%v（首次 %+v）", where(), res, err, firstResult)
				}
				if reqs := h.requestsSince(mark); len(reqs) > 0 {
					t.Fatalf("%s：重复调用不应再创建会话或重发 prompt，Fake 收到了 %v", where(), draftTestMethods(reqs))
				}
			default:
				if err != nil {
					t.Fatalf("%s：首次有效调用应成功，实际为 %v", where(), err)
				}
				draftTestVisible(t, h, res, cwd)
				started, firstResult, startedMsg = true, res, msg
				h.waitReleased(res.Session.NativeSessionID)
			}
		}

		// 整个过程中至多创建一个会话、发送一次首条消息。
		log := h.log()
		wantOnce := 0
		if started {
			wantOnce = 1
		}
		if n := log.Count(kiro.MethodSessionNew); n != wantOnce {
			t.Fatalf("session/new 应调用 %d 次，实际 %d 次", wantOnce, n)
		}
		if n := log.Count(kiro.MethodSessionPrompt); n != wantOnce {
			t.Fatalf("session/prompt 应调用 %d 次，实际 %d 次", wantOnce, n)
		}
	})
}
