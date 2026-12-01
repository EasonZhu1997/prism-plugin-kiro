// Feature: prism-plugin-kiro, Property 34: 回放更新不作实时事件
// 覆盖：需求 13.5、13.11

package kiro

import (
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"
	"testing/quick"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// replayPropSelection 是会话的当前选择：模式、模型与 Autopilot。
type replayPropSelection struct{ mode, model, autopilot string }

// replayPropText 构造一条 agent_message_chunk 的 update；marked 为 true 时带 _meta.kiro.replay 标记。
func replayPropChunk(text string, marked bool) string {
	meta := ""
	if marked {
		meta = `,"_meta":{"kiro":{"replay":true}}`
	}
	return fmt.Sprintf(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%q}%s}`, text, meta)
}

// 对任意 session/load 期间到达的更新、带 replay 标记的在途更新，以及加载前后选择是否变化：这些更新只记入正文，
// 不作为实时 Plugin_Event 交给 Update；load 返回后，当且仅当当前选择或 Option_Catalog 与加载前不同，调用一次 CatalogChanged。
func TestPropReplayNotLiveAndCatalogChangeIffDifferent(t *testing.T) {
	const sid = "sess_replay-prop"
	modes := []string{"vibe", "spec", "quick-spec"}
	models := []string{"auto", "claude-sonnet-4.5"}
	autopilots := []string{"on", "off"}

	prop := func(seed int64) bool {
		rng := rand.New(rand.NewSource(seed))

		// 加载期间到达的更新：一部分不带标记（响应之前到达即视为回放），一部分带 replay 标记。
		var during []string
		for i, n := 0, rng.Intn(5); i < n; i++ {
			during = append(during, sessTestRaw(sid, replayPropChunk(fmt.Sprintf("during-load-%d", i), rng.Intn(2) == 0)))
		}
		sel := replayPropSelection{mode: "vibe", model: "auto", autopilot: "on"}
		r := sessTestNewRig(t, &fakeacp.Scenario{
			Quiet: true,
			Sessions: []fakeacp.SessionSpec{{
				SessionID: sid, Cwd: "/workspace/replay-prop", Title: "回放属性",
				Mode: sel.mode, Model: sel.model, Autopilot: sel.autopilot,
				Turns: []fakeacp.TurnSpec{
					{User: &fakeacp.UserSpec{Text: "hist-user-1"}, Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "hist-reply-1"}}},
					{User: &fakeacp.UserSpec{Text: "hist-user-2"}, Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "hist-reply-2"}}},
				},
			}},
			// 响应之后仍在途的回放更新（带 replay 标记），数量随机。
			Load:   fakeacp.LoadSpec{NoTrailing: true, ReplayAfterResponse: rng.Intn(4)},
			Faults: []fakeacp.Fault{{Method: MethodSessionLoad, SessionID: sid, RawLinesBefore: during}},
		})
		cwd := r.cwdOf(sid)
		other := &sessTestProvider{world: r.world, log: redact.NewLogger(io.Discard, redact.New())}
		defer other.close()
		oc := NewACPClient(other, ClientOptions{Logger: other.log})

		wantCatalogEvents := 0
		barriers := map[string]int{} // 每个 autopilot 取值的屏障次数（匹配按取值计数）
		known := false               // 管理器是否已经知道该会话的目录
		for load, loads := 0, 2+rng.Intn(3); load < loads; load++ {
			// 其他客户端在两次加载之间随机改变选择（可能改成相同的值）。
			prev := sel
			if load > 0 {
				if err := replayPropOtherClient(r, oc, sid, cwd, rng, &sel, modes, models, autopilots); err != nil {
					t.Logf("种子 %d：其他客户端失败：%v", seed, err)
					return false
				}
			}
			changed := !known || sel != prev
			lease, err := r.m.Acquire(r.ctx, sid, cwd)
			if err != nil {
				t.Logf("种子 %d：Acquire 失败：%v", seed, err)
				return false
			}
			known = true
			if changed {
				wantCatalogEvents++
			}
			// 屏障：以当前值写 autopilot，产生一条实时 config_option_update；同一会话的分发有序，它送达时，
			// 加载期间与之前排进队列的事件都已送达。
			cat, _ := r.m.Catalog(sid)
			if cat.Autopilot == nil || cat.Autopilot.CurrentValue != sel.autopilot || cat.CurrentMode != sel.mode || cat.Model.CurrentValue != sel.model {
				t.Logf("种子 %d：加载后的目录与期望的选择不符：%+v 期望 %+v", seed, cat, sel)
				return false
			}
			if err := r.client.SetConfigOption(r.ctx, sid, ConfigIDAutopilot, sel.autopilot); err != nil {
				t.Logf("种子 %d：SetConfigOption 失败：%v", seed, err)
				return false
			}
			barriers[sel.autopilot]++
			r.updatesMatching(sid, barriers[sel.autopilot], "实时的 config_option_update", sessTestConfigUpdate(ConfigIDAutopilot, sel.autopilot))

			events := r.rec.snapshot()
			for _, e := range sessTestOf(events, sessTestUpdate, sid) {
				if c := e.update.Update.Content; c != nil && (strings.HasPrefix(c.Text, "hist-") || strings.HasPrefix(c.Text, "during-load-")) {
					t.Logf("种子 %d：回放更新 %q 被当成了实时事件", seed, c.Text)
					return false
				}
				if e.update.Update.IsReplay() {
					t.Logf("种子 %d：带 replay 标记的更新被当成了实时事件", seed)
					return false
				}
			}
			if got := len(sessTestOf(events, sessTestCatalog, sid)); got != wantCatalogEvents {
				t.Logf("种子 %d：第 %d 次加载后 CatalogChanged 共 %d 次，期望 %d 次（选择 %+v → %+v）", seed, load+1, got, wantCatalogEvents, prev, sel)
				return false
			}
			lease.Release()
		}
		return true
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 100, Rand: rand.New(rand.NewSource(34))}); err != nil {
		t.Fatal(err)
	}
}

// replayPropOtherClient 让另一个 Kiro 客户端加载会话、随机改变模式、模型与 Autopilot（可能改成相同的值）后关闭会话，
// 并更新 sel。
func replayPropOtherClient(r *sessTestRig, oc *ACPClient, sid, cwd string, rng *rand.Rand, sel *replayPropSelection, modes, models, autopilots []string) error {
	if _, err := oc.SessionLoad(r.ctx, LoadSessionParams{SessionID: sid, Cwd: cwd}); err != nil {
		return err
	}
	if rng.Intn(2) == 0 {
		sel.mode = modes[rng.Intn(len(modes))]
		if err := oc.SetMode(r.ctx, sid, sel.mode); err != nil {
			return err
		}
	}
	if rng.Intn(2) == 0 {
		sel.model = models[rng.Intn(len(models))]
		if err := oc.SetConfigOption(r.ctx, sid, ConfigIDModel, sel.model); err != nil {
			return err
		}
	}
	if rng.Intn(2) == 0 {
		sel.autopilot = autopilots[rng.Intn(len(autopilots))]
		if err := oc.SetConfigOption(r.ctx, sid, ConfigIDAutopilot, sel.autopilot); err != nil {
			return err
		}
	}
	return oc.SessionClose(r.ctx, sid)
}
