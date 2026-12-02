package adapter

// Feature: prism-plugin-kiro, Property 36: 无订阅则停止轮询
// 覆盖：需求 13.9
//
// 随机生成订阅与退订序列（若干会话、同一会话可以多个订阅），时钟用 kiro.ManualClock。每一步之后：存在至少一个活动订阅时，
// 推进一个轮询间隔恰好读取一次 session/list（多个订阅与会话共用）；没有任何订阅时，轮询不再计时（ManualClock 上没有等待中的
// 计时器），推进时钟也不读取 session/list，各会话的轮询状态都已移除。

import (
	"fmt"
	"math/rand"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// propBPollOp 是一步订阅（Subscribe 为 true）或退订会话 Session 的一个订阅。
type propBPollOp struct {
	Subscribe bool
	Session   int
}

type propBPollCase struct {
	Sessions int
	Ops      []propBPollOp
}

// propBGenPoll 生成合法的序列：退订只针对仍然存在的订阅。
func propBGenPoll(r *rand.Rand) propBPollCase {
	c := propBPollCase{Sessions: 1 + r.Intn(3)}
	counts := make([]int, c.Sessions)
	for i, n := 0, 2+r.Intn(8); i < n; i++ {
		s := r.Intn(c.Sessions)
		if counts[s] == 0 || r.Intn(2) == 0 {
			counts[s]++
			c.Ops = append(c.Ops, propBPollOp{Subscribe: true, Session: s})
			continue
		}
		counts[s]--
		c.Ops = append(c.Ops, propBPollOp{Session: s})
	}
	return c
}

func TestPropertyBNoSubscriptionStopsPolling(t *testing.T) {
	propBCheck(t, 3601, propBGenPoll, func(t *testing.T, c propBPollCase) error {
		ids := make([]string, c.Sessions)
		for i := range ids {
			ids[i] = fmt.Sprintf("sess_pb36-%d", i)
		}
		h := harnessNew(t, harnessSessionScenario(ids...), harnessManualClock())
		subs := make([][]*harnessCollector[pluginbridge.PluginEvent], c.Sessions)

		for step, op := range c.Ops {
			if op.Subscribe {
				subs[op.Session] = append(subs[op.Session], h.subscribe(h.native(ids[op.Session])))
			} else {
				last := len(subs[op.Session]) - 1
				sub := subs[op.Session][last]
				subs[op.Session] = subs[op.Session][:last]
				sub.stop()
				sub.waitClosed("退订后 channel 关闭")
			}

			var active []string
			for i, list := range subs {
				if len(list) > 0 {
					active = append(active, ids[i])
				}
			}
			if len(active) > 0 {
				// 有活动订阅：基线读完之后在 ManualClock 上计时，推进一个间隔恰好读一次 session/list。
				subscribeTestAwaitIdle(t, h, active...)
				before := h.log().Count(kiro.MethodSessionList)
				subscribeTestPollOnce(t, h, true)
				if got := h.log().Count(kiro.MethodSessionList) - before; got != 1 {
					return fmt.Errorf("第 %d 步之后有活动订阅 %v：推进一个间隔应读取 1 次 session/list，实际 %d 次", step+1, active, got)
				}
				continue
			}
			// 没有任何订阅：轮询停止计时，推进时钟不读取 session/list。
			h.eventually("没有订阅后轮询停止计时", func() bool { return len(h.manual.Pending()) == 0 })
			for _, id := range ids {
				if _, ok := subscribeTestWatch(h, id); ok {
					return fmt.Errorf("第 %d 步之后没有订阅，会话 %s 的轮询状态应已移除", step+1, id)
				}
			}
			before := h.log().Count(kiro.MethodSessionList)
			for range 2 {
				h.manual.Advance(h.a.pollInterval)
			}
			if got := h.log().Count(kiro.MethodSessionList) - before; got != 0 {
				return fmt.Errorf("第 %d 步之后没有订阅：不应读取 session/list，实际读取了 %d 次", step+1, got)
			}
			if n := len(h.manual.Pending()); n != 0 {
				return fmt.Errorf("第 %d 步之后没有订阅：推进时钟后仍有 %d 个等待中的计时器", step+1, n)
			}
		}
		return nil
	})
}
