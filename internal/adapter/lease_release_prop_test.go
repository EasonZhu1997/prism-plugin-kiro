package adapter

// Feature: prism-plugin-kiro, Property 37: 空闲时不持有会话占用
// 覆盖：需求 4.12、9.4、9.6、9.7、9.8
//
// 随机交错 send、Turn 结束、prompt 被 SessionHeldElsewhereError 拒绝、readHistoryStream、verifyVisibility、需要加载的切换动作
// 与 adapter.close（读取与切换类的操作随机地并发执行）。每个操作完成、没有其他使用者时：会话在插件一侧打开当且仅当它有
// 插件发起的 Active_Turn，Fake 里打开的会话恰好就是这些会话（被拒的 prompt、读取与动作结束后立即 session/close；有 Active_Turn
// 时读取不重复加载，也不关闭）。最后每次 session/new 与 session/load 都恰好对应一次 session/close，没有未配对的打开；
// adapter.close 之后没有任何 Loaded_Session。

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

func TestPropertyIdleSessionsHoldNoLease(t *testing.T) {
	propDCheck(t, 100, 37, func(seed int64) error {
		r := propDRand(seed)
		const sessA, sessB, sessHeld = "sess_prop-d-lease-a", "sess_prop-d-lease-b", "sess_prop-d-lease-held"
		idle := []string{sessA, sessB}
		all := []string{sessA, sessB, sessHeld}

		// 操作序列：0 send、1 结束 Turn、2 被占用的会话 send、3 读历史、4 verifyVisibility、5 切换、6 adapter.close。
		type step struct {
			op      int
			session string
		}
		var steps []step
		sends := 0
		for i, n := 0, propDPick(r, 4, 12); i < n; i++ {
			op := r.Intn(6)
			if r.Intn(14) == 0 {
				op = 6
			}
			s := idle[r.Intn(2)]
			if op >= 3 && op <= 5 && r.Intn(4) == 0 {
				s = sessHeld
			}
			if op == 5 && s == sessHeld {
				s = sessA
			}
			if op == 0 {
				sends++
			}
			steps = append(steps, step{op, s})
		}

		sc := harnessSessionScenario(sessA, sessB)
		sc.Sessions = append(sc.Sessions, fakeacp.SessionSpec{SessionID: sessHeld, Cwd: "/workspace/lease-held", Title: "被占用的会话",
			HeldBy: &fakeacp.HolderSpec{Name: "Kiro IDE", PID: 4242}})
		for n := 1; n <= sends; n++ {
			sc.Prompt.Rules = append(sc.Prompt.Rules, fakeacp.PromptRule{TextContains: fmt.Sprintf("[g%d]", n), Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{
				{Type: fakeacp.StepMessage, Text: "开始"},
				{Type: fakeacp.StepGate, Name: fmt.Sprintf("propd-lease-%d", n)},
				{Type: fakeacp.StepMessage, Text: "结束"},
			}}})
		}
		h := harnessNew(t, sc)

		active := map[string]*kiro.Turn{}
		gate := map[string]int{}
		closed := false
		sendNo := 0

		// check 检查没有其他使用者时的状态：插件一侧与 Fake 里打开的会话恰好是有 Active_Turn 的会话。
		check := func(what string) error {
			var want []string
			for _, s := range all {
				_, has := h.sm.ActiveTurn(s)
				if has != (active[s] != nil) {
					return fmt.Errorf("%s：会话 %s 的 Active_Turn 状态与预期不符", what, s)
				}
				if open := h.sm.IsOpen(s); open != has {
					return fmt.Errorf("%s：会话 %s 打开=%v，有 Active_Turn=%v：空闲时不应持有会话", what, s, open, has)
				}
				if has {
					want = append(want, s)
				}
			}
			slices.Sort(want)
			ctx, cancel := context.WithTimeout(h.ctx, harnessTimeout)
			defer cancel()
			if _, err := h.world.WaitLog(ctx, func(l *fakeacp.Log) bool {
				open := l.OpenSessions()
				slices.Sort(open)
				return slices.Equal(open, want)
			}); err != nil {
				return fmt.Errorf("%s：Fake 中打开的会话应为 %v，实际 %v", what, want, h.log().OpenSessions())
			}
			return nil
		}

		run := func(st step) error {
			switch st.op {
			case 0:
				if closed {
					return nil
				}
				sendNo++
				receipt, err := h.a.Send(h.reqCtx(), h.native(st.session), harnessMessage(fmt.Sprintf("[g%d] 请处理", sendNo)))
				if active[st.session] != nil {
					if err == nil {
						return fmt.Errorf("会话 %s 正在执行任务时 send 应被拒绝", st.session)
					}
					return nil
				}
				if err != nil || !receipt.Accepted {
					return fmt.Errorf("send 应成功：%+v、%v", receipt, err)
				}
				turn, ok := h.sm.Turn(receipt.NativeMessageID)
				if !ok {
					return fmt.Errorf("找不到 Turn %s", receipt.NativeMessageID)
				}
				active[st.session], gate[st.session] = turn, sendNo
			case 1:
				if turn := active[st.session]; turn != nil && !closed {
					h.world.OpenGate(fmt.Sprintf("propd-lease-%d", gate[st.session]))
					h.waitTurn(turn)
					active[st.session] = nil
				}
			case 2:
				if closed {
					return nil
				}
				_, err := h.a.Send(h.reqCtx(), h.native(sessHeld), harnessMessage("你好"))
				// 同时有另一个 send 正在向这个会话发 prompt 时，后到的 send 得到“会话忙”，同样不受理。
				if code := bridgeserver.CodeOf(err); code != bridgeserver.CodeSessionInUse && code != bridgeserver.CodeSessionBusy {
					return fmt.Errorf("被其他客户端占用的会话应返回 session_in_use（并发时为 session_busy），实际 %v", err)
				}
			case 3:
				if !closed {
					historyTestRead(t, h, st.session, 3)
				}
			case 4:
				if !closed {
					if _, err := h.a.VerifyVisibility(h.reqCtx(), h.native(st.session), "不存在的标记"); err != nil {
						return fmt.Errorf("verifyVisibility 应成功：%w", err)
					}
				}
			case 5:
				if !closed {
					// 切换可能因会话正在执行任务等原因被拒绝，这里只关心它之后不持有会话。
					_, _ = controlTestControl(h, st.session, actionModelSwitch, controlTestOption("claude-sonnet-4.5"), "")
				}
			}
			return nil
		}

		for i := 0; i < len(steps); {
			st := steps[i]
			switch st.op {
			case 6:
				ctx, cancel := context.WithTimeout(h.ctx, harnessTimeout)
				err := h.a.Close(ctx)
				cancel()
				if err != nil {
					return fmt.Errorf("adapter.close 应成功：%w", err)
				}
				closed = true
				i = len(steps)
				continue
			case 3, 4, 5, 2:
				// 读取、切换与被拒的 send 可以并发：连续的这类操作作为一批同时执行。
				j := i
				for j < len(steps) && j-i < 3 && steps[j].op >= 2 && steps[j].op <= 5 {
					j++
				}
				errs := make([]error, j-i)
				var wg sync.WaitGroup
				for k := i; k < j; k++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						errs[k-i] = run(steps[k])
					}()
				}
				wg.Wait()
				for _, err := range errs {
					if err != nil {
						return err
					}
				}
				i = j
			default:
				if err := run(st); err != nil {
					return err
				}
				i++
			}
			if closed {
				break
			}
			if err := check(fmt.Sprintf("第 %d 个操作之后", i)); err != nil {
				return err
			}
		}

		// 收尾：结束全部 Turn（没有 adapter.close 时），再 adapter.close。
		if !closed {
			for _, s := range idle {
				if err := run(step{1, s}); err != nil {
					return err
				}
			}
			if err := check("全部 Turn 结束之后"); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(h.ctx, harnessTimeout)
			err := h.a.Close(ctx)
			cancel()
			if err != nil {
				return fmt.Errorf("adapter.close 应成功：%w", err)
			}
			closed = true
		}
		for _, s := range all {
			if h.sm.IsOpen(s) {
				return fmt.Errorf("adapter.close 之后会话 %s 不应仍是 Loaded_Session", s)
			}
		}
		ctx, cancel := context.WithTimeout(h.ctx, harnessTimeout)
		defer cancel()
		l, err := h.world.WaitLog(ctx, func(l *fakeacp.Log) bool { return len(l.OpenSessions()) == 0 })
		if err != nil {
			return fmt.Errorf("adapter.close 之后 Fake 中不应有打开的会话：%v", h.log().OpenSessions())
		}
		opens := l.Count(kiro.MethodSessionNew) + l.Count(kiro.MethodSessionLoad)
		if closes := l.Count(kiro.MethodSessionClose); opens != closes || len(l.UnpairedOpens()) != 0 {
			return fmt.Errorf("每次 session/new 与 session/load 应恰好对应一次 session/close：打开 %d 次，关闭 %d 次，未配对 %v",
				opens, closes, l.UnpairedOpens())
		}
		return nil
	})
}
