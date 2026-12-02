package adapter

// Feature: prism-plugin-kiro, Property 33: 重命名与删除
//
// 覆盖：需求 19.1、19.2、19.4、19.5、19.6
//
// 随机生成名称（带随机的首尾空白，含纯空白与空串）与会话忙闲状态（忙：有已受理的插件 Turn）：
//   - 去除首尾空白后非空的 rename：调用一次 _kiro/session/rename，标题为 trim 后的名称；推送带新标题的 session_hint
//     （闲时为 idle 的 session.info，忙时为带 run_id 的运行中 session.updated）。
//   - trim 后为空的 rename：返回中文参数错误，不向 Kiro CLI 发任何请求。
//   - delete：忙时返回 session_busy，不发请求、不删除；闲时返回 OK、删除会话并推送 session.deleted。

import (
	"errors"
	"math/rand"
	"strings"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// propEPads 是名称首尾的空白：strings.TrimSpace 会去掉的各种空白字符。
var propEPads = []string{" ", "\t", "\n", "\r", "\u3000", "\u00a0", "  "}

// propEPad 返回 0–3 个随机空白字符。
func propEPad(r *rand.Rand) string {
	var b strings.Builder
	for range r.Intn(4) {
		b.WriteString(propEPick(r, propEPads))
	}
	return b.String()
}

// propEName 返回随机名称：核心由中英文字符、数字与内部空格组成（首尾不是空白），两侧各有随机空白。
func propEName(r *rand.Rand) (raw, trimmed string) {
	pool := []rune("abcXYZ019_-会话重命名终端标题")
	n := 1 + r.Intn(8)
	core := make([]rune, n)
	for i := range core {
		core[i] = pool[r.Intn(len(pool))]
		if i > 0 && i < n-1 && r.Intn(5) == 0 {
			core[i] = ' '
		}
	}
	trimmed = string(core)
	return propEPad(r) + trimmed + propEPad(r), trimmed
}

func TestPropRenameAndDelete(t *testing.T) {
	propECheck(t, 3301, func(t *testing.T, r *rand.Rand) {
		const id = controlTestSession
		busy := r.Intn(2) == 0
		h := harnessNew(t, controlTestRunningScenario())
		cwd := h.cwdOf(id)
		var turn *kiro.Turn
		if busy {
			turn = h.prompt(id, "开始一个长任务")
			h.eventually("Turn 被受理", turn.IsAcked)
		}
		finish := func() {
			if busy {
				h.world.OpenGate(controlTestGate)
				h.waitTurn(turn)
				h.waitReleased(id)
			}
		}
		action := r.Intn(3)
		// 订阅会在后台读取 session/list，只在需要事件的情形订阅，使其余情形可以断言没有向 Kiro CLI 发请求。
		var sub *harnessCollector[pluginbridge.PluginEvent]
		if action == 0 || (action == 2 && !busy) {
			sub = h.subscribe(h.native(id))
		}
		mark := h.mark()

		switch action {
		case 0: // 名称非空的 rename
			raw, title := propEName(r)
			res, err := controlTestControl(h, id, actionRename, nil, raw)
			if err != nil {
				t.Fatalf("rename %q（忙=%v）失败：%v", raw, busy, err)
			}
			if !res.OK || res.Details["title"] != title {
				t.Errorf("rename 应返回 OK 与新标题 %q，实际为 %+v", title, res)
			}
			calls := controlTestRequests(h.requestsSince(mark), kiro.MethodKiroSessionRename)
			if len(calls) != 1 {
				t.Fatalf("rename %q 应调用一次 _kiro/session/rename，实际 %d 次", raw, len(calls))
			}
			if p := controlTestParams(t, calls[0]); p["sessionId"] != id || p["title"] != title {
				t.Errorf("_kiro/session/rename 的参数应为会话与 trim 后的标题 %q，实际为 %v", title, p)
			}
			if info, _ := h.world.Session(id); info.Title != title {
				t.Errorf("Fake 中的标题应为 %q，实际为 %q", title, info.Title)
			}
			ev := sub.waitFor("带新标题的会话事件", func(e pluginbridge.PluginEvent) bool {
				if busy {
					return e.Type == eventSessionUpdated && e.Status == statusRunning && e.Payload[payloadRunID] == turn.RunID() &&
						controlTestHint(e)["title"] == title
				}
				return e.Type == eventSessionInfo && e.Status == statusIdle && e.Payload[payloadRunID] == nil && controlTestHint(e)["title"] == title
			})
			if hint := controlTestHint(ev); hint["cwd"] != cwd || hint["native_session_id"] != id {
				t.Errorf("session_hint 应带会话 ID 与原工作目录，实际为 %v", hint)
			}
			if snap, _ := ev.Payload[payloadDetailSnapshot].(map[string]any); snap["title"] != title {
				t.Errorf("事件的 detail_snapshot 应为新标题 %q，实际为 %v", title, snap["title"])
			}
			finish()

		case 1: // 名称为空或纯空白的 rename
			raw := propEPad(r)
			if raw == "" && r.Intn(2) == 0 {
				raw = propEPick(r, propEPads)
			}
			_, err := controlTestControl(h, id, actionRename, nil, raw)
			if err == nil || !strings.HasPrefix(err.Error(), "参数错误") {
				t.Errorf("名称 %q 应返回中文参数错误，实际为 %v", raw, err)
			}
			if reqs := h.requestsSince(mark); len(reqs) != 0 {
				t.Errorf("名称 %q 为空时不应调用 Kiro CLI，Fake 收到了 %s", raw, reqs[0].Method)
			}
			if info, _ := h.world.Session(id); info.Title != "测试会话 1" {
				t.Errorf("标题不应改变，实际为 %q", info.Title)
			}
			finish()

		default: // delete
			_, err := controlTestControl(h, id, actionDelete, nil, "")
			if busy {
				if code := bridgeserver.CodeOf(err); code != bridgeserver.CodeSessionBusy || !errors.Is(err, kiro.ErrSessionBusy) {
					t.Errorf("有 Active_Turn 时 delete 应返回 session_busy，实际 code=%s err=%v", code, err)
				}
				if reqs := h.requestsSince(mark); len(reqs) != 0 {
					t.Errorf("忙会话的 delete 不应调用 Kiro CLI，Fake 收到了 %s", reqs[0].Method)
				}
				if info, _ := h.world.Session(id); info.Deleted {
					t.Errorf("忙会话不应被删除")
				}
				finish()
				return
			}
			if err != nil {
				t.Fatalf("闲会话 delete 应成功：%v", err)
			}
			if info, _ := h.world.Session(id); !info.Deleted {
				t.Errorf("delete 成功后 Fake 中的会话应已删除")
			}
			ev := sub.waitFor("session.deleted", func(e pluginbridge.PluginEvent) bool { return e.Type == eventSessionDeleted })
			if hint := controlTestHint(ev); hint["change"] != hintChangeDeleted || hint["native_session_id"] != id || hint["cwd"] != cwd {
				t.Errorf("session.deleted 的 session_hint 不正确：%v", hint)
			}
		}
	})
}
