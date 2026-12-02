package adapter

// Feature: prism-plugin-kiro, Property 17: 列表/选择/挂载不加载会话
// 覆盖：需求 8.10、9.5、13.6
//
// 随机组合 listSessions、conversation.select、attachSession、subscribe 与退订（目标含本机会话、remote 会话与不存在的会话）：
// 插件只向 Kiro CLI 发 initialize 与 session/list，Fake 的记录里没有 session/load、session/prompt 或任何会话的打开；订阅在
// 不加载会话的前提下完成基线读取。本机会话的 select 与 attach 成功，remote 与不存在的会话返回 control_target_stale:。

import (
	"fmt"
	"math/rand"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	propBOpList = iota
	propBOpSelect
	propBOpAttach
	propBOpSubscribe
	propBOpUnsubscribe
	propBOpKinds
)

// propBNoLoadOp 是一次随机调用；Target 为 0..Locals-1 表示本机会话，Locals 为 remote 会话，其后为不存在的会话。
type propBNoLoadOp struct {
	Kind   int
	Target int
}

type propBNoLoadCase struct {
	Locals   int
	PageSize int
	Ops      []propBNoLoadOp
}

func propBGenNoLoad(r *rand.Rand) propBNoLoadCase {
	c := propBNoLoadCase{Locals: 1 + r.Intn(4), PageSize: r.Intn(4)}
	for i, n := 0, 1+r.Intn(10); i < n; i++ {
		c.Ops = append(c.Ops, propBNoLoadOp{Kind: r.Intn(propBOpKinds), Target: r.Intn(c.Locals + 2)})
	}
	return c
}

func TestPropertyBListSelectAttachSubscribeNeverLoad(t *testing.T) {
	propBCheck(t, 1701, propBGenNoLoad, func(t *testing.T, c propBNoLoadCase) error {
		ids := make([]string, 0, c.Locals+2)
		sc := &fakeacp.Scenario{ListPageSize: c.PageSize}
		for i := 0; i < c.Locals; i++ {
			id := fmt.Sprintf("sess_pb17-local-%d", i)
			ids = append(ids, id)
			sc.Sessions = append(sc.Sessions, fakeacp.SessionSpec{SessionID: id, Cwd: fmt.Sprintf("/workspace/pb17/%d", i), Title: "本机会话"})
		}
		sc.Sessions = append(sc.Sessions, fakeacp.SessionSpec{SessionID: "sess_pb17-remote", Cwd: "/workspace/pb17/remote", Title: "远程会话", Source: "remote"})
		ids = append(ids, "sess_pb17-remote", "sess_pb17-missing")
		h := harnessNew(t, sc)

		var subs []*harnessCollector[pluginbridge.PluginEvent]
		var subIDs []string
		reads := 0
		for _, op := range c.Ops {
			id := ids[op.Target]
			local := op.Target < c.Locals
			switch op.Kind {
			case propBOpList:
				reads++
				if _, err := h.a.ListSessions(h.reqCtx()); err != nil {
					return fmt.Errorf("listSessions 失败：%v", err)
				}
			case propBOpSelect:
				reads++
				res, err := h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{Session: h.native(id), Action: "conversation.select"})
				if local && (err != nil || !res.OK || res.ThreadID != id) {
					return fmt.Errorf("本机会话 %s 的 conversation.select 应成功，实际为 %+v、%v", id, res, err)
				}
				if !local && !isStaleTarget(err) {
					return fmt.Errorf("会话 %s 的 conversation.select 应返回 control_target_stale:，实际为 %v", id, err)
				}
			case propBOpAttach:
				reads++
				got, err := h.a.AttachSession(h.reqCtx(), pluginbridge.AttachSessionRequest{PluginID: PluginID, NativeSessionID: id, NativeThreadID: id})
				if local && (err != nil || got.NativeSessionID != id) {
					return fmt.Errorf("本机会话 %s 的 attachSession 应成功，实际为 %+v、%v", id, got, err)
				}
				if !local && !isStaleTarget(err) {
					return fmt.Errorf("会话 %s 的 attachSession 应返回 control_target_stale:，实际为 %v", id, err)
				}
			case propBOpSubscribe:
				if !local {
					continue // 订阅的是 Hub 已知的本机会话
				}
				reads++
				subs = append(subs, h.subscribe(h.native(id)))
				subIDs = append(subIDs, id)
			case propBOpUnsubscribe:
				if len(subs) > 0 {
					subs[0].stop()
					subs, subIDs = subs[1:], subIDs[1:]
				}
			}
		}
		// 订阅的基线读取在后台进行：等它们完成之后再检查记录。
		for _, id := range subIDs {
			id := id
			h.eventually("订阅的基线读取", func() bool {
				w, ok := subscribeTestWatch(h, id)
				return ok && w.seen
			})
		}

		log := h.log()
		for _, r := range log.Requests() {
			if r.Method != kiro.MethodInitialize && r.Method != kiro.MethodSessionList {
				return fmt.Errorf("只应调用 initialize 与 session/list，Fake 还收到了 %s", r.Method)
			}
		}
		if n := log.Count(kiro.MethodSessionLoad); n != 0 {
			return fmt.Errorf("不应调用 session/load，实际 %d 次", n)
		}
		if spans := log.Spans(""); len(spans) > 0 {
			return fmt.Errorf("不应打开任何会话，Fake 记录了 %+v", spans)
		}
		if reads > 0 && log.Count(kiro.MethodSessionList) == 0 {
			return fmt.Errorf("执行了 %d 次读取类调用，却没有调用 session/list", reads)
		}
		return nil
	})
}
