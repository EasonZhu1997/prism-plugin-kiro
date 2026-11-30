package adapter

// 本文件以进程内的 Fake ACP 代理测试 control.go 的 rename 与 delete（任务 26.2）：重命名去除首尾空白后调用一次已公布的重命名
// 方法，只改会话记录的标题并推送带新标题与原工作目录的 session.info（设计决定 D13），空名称不调用 Kiro CLI；删除调用已公布
// 的删除方法，推送 session_hint.change 为 deleted 的 session.deleted 并从缓存中移除会话记录，有 Active_Turn 时返回
// session_busy 且不删除；两者都不加载会话。测试辅助以 controlTest 开头，定义在 control_switch_test.go。

import (
	"errors"
	"strings"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// controlTestHint 返回事件 payload 中的 session_hint；没有时返回 nil。
func controlTestHint(e pluginbridge.PluginEvent) map[string]any {
	hint, _ := e.Payload[payloadSessionHint].(map[string]any)
	return hint
}

// controlTestNoLoad 断言 Fake 从未收到 session/load，也没有打开着的会话（rename 与 delete 不加载会话）。
func controlTestNoLoad(t *testing.T, h *harness, what string) {
	t.Helper()
	log := h.log()
	if n := log.Count(kiro.MethodSessionLoad); n != 0 {
		t.Errorf("%s 不应加载会话，Fake 收到了 %d 次 session/load", what, n)
	}
	if open := log.OpenSessions(); len(open) != 0 {
		t.Errorf("%s 之后不应有打开着的会话：%v", what, open)
	}
}

// 覆盖：需求 19.1（Name 去除首尾空白后调用一次 _kiro/session/rename，标题为去除首尾空白后的名称）、需求 19.5（返回 OK，订阅
// 在 5 秒内收到 session_hint.title 为新标题、cwd 为原工作目录的事件；没有插件 Turn 时为 idle、不带 run_id 的 session.info，
// 设计决定 D13）；会话记录只改标题、cwd 保持不变，返回与推送的详情都是新标题，全程不加载会话
func TestControlSessionRename(t *testing.T) {
	const id = controlTestSession
	const title = "整理后的会话标题"
	h := harnessNew(t, harnessSessionScenario(id))
	cwd := h.cwdOf(id)
	sub := h.subscribe(h.native(id))
	mark := h.mark()
	start := time.Now()

	res, err := controlTestControl(h, id, actionRename, nil, " \t"+title+"  ")
	if err != nil {
		t.Fatalf("rename 失败：%v", err)
	}
	if !res.OK || res.Action != actionRename || res.ThreadID != id || res.Details["title"] != title {
		t.Errorf("rename 应返回 OK 与新标题的详情，实际为 %+v", res)
	}
	calls := controlTestRequests(h.requestsSince(mark), kiro.MethodKiroSessionRename)
	if len(calls) != 1 {
		t.Fatalf("rename 应调用一次 _kiro/session/rename，实际 %d 次", len(calls))
	}
	if p := controlTestParams(t, calls[0]); p["sessionId"] != id || p["title"] != title {
		t.Errorf("_kiro/session/rename 的参数应为会话 ID 与去除首尾空白的标题，实际为 %v", p)
	}
	if info, _ := h.world.Session(id); info.Title != title {
		t.Errorf("Fake 中会话的标题应为 %q，实际为 %q", title, info.Title)
	}
	if rec, ok := h.a.cachedSession(id); !ok || rec.Title != title || rec.Cwd != cwd || rec.SessionID != id {
		t.Errorf("会话记录应只改标题、保留工作目录，实际 ok=%v rec=%+v", ok, rec)
	}

	ev := sub.waitFor("新标题的 session.info", func(e pluginbridge.PluginEvent) bool {
		return e.Type == eventSessionInfo && controlTestHint(e)["title"] == title
	})
	if elapsed := time.Since(start); elapsed > controlTestEventWait {
		t.Errorf("订阅在 %v 之后才收到 session.info，应在 %v 之内", elapsed, controlTestEventWait)
	}
	if ev.Status != statusIdle || ev.Summary != controlSummaryRenamed || ev.Payload[payloadRunID] != nil {
		t.Errorf("重命名的 session.info 应为 idle、说明为 %q、不带 run_id，实际为 %s、%q、%v", controlSummaryRenamed, ev.Status, ev.Summary, ev.Payload[payloadRunID])
	}
	if hint := controlTestHint(ev); hint["cwd"] != cwd || hint["native_session_id"] != id || hint["change"] != nil {
		t.Errorf("session_hint 应带会话 ID 与原工作目录、不带 change，实际为 %v", hint)
	}
	if snap, _ := ev.Payload[payloadDetailSnapshot].(map[string]any); snap["title"] != title {
		t.Errorf("session.info 的 detail_snapshot 应为新标题，实际为 %v", snap["title"])
	}
	if snap := controlTestDetail(t, h, id); snap["title"] != title || snap["cwd"] != cwd {
		t.Errorf("rename 之后 readDetail 的 title、cwd = %v、%v，应为 %s、%s", snap["title"], snap["cwd"], title, cwd)
	}
	controlTestNoLoad(t, h, "rename")
}

// 覆盖：需求 19.2（Name 为空或去除首尾空白后为空时返回中文参数错误，不调用 Kiro CLI）
func TestControlSessionRenameEmptyName(t *testing.T) {
	const id = controlTestSession
	h := harnessNew(t, harnessSessionScenario(id))
	for _, name := range []string{"", "   ", "\t\n\u3000"} {
		mark := h.mark()
		_, err := controlTestControl(h, id, actionRename, nil, name)
		if err == nil || !strings.HasPrefix(err.Error(), "参数错误") || !strings.Contains(err.Error(), "名称不能为空") {
			t.Errorf("名称 %q 应返回中文参数错误，实际为 %v", name, err)
		}
		if reqs := h.requestsSince(mark); len(reqs) != 0 {
			t.Errorf("名称 %q 为空时不应调用 Kiro CLI，Fake 收到了 %s", name, reqs[0].Method)
		}
	}
	if info, _ := h.world.Session(id); info.Title != "测试会话 1" {
		t.Errorf("会话标题不应改变，实际为 %q", info.Title)
	}
}

// 覆盖：需求 19.3（调用 Kiro CLI 公布的删除方法：标准 session/delete，未公布时为 _kiro/session/delete）、需求 19.6（返回 OK，
// 订阅收到 session_hint.change 为 deleted、带删除前标题与工作目录的 session.deleted）；删除后会话记录从缓存中移除，全程不加载
// 会话
func TestControlSessionDelete(t *testing.T) {
	const id = controlTestSession
	cases := []struct {
		name          string
		init          fakeacp.InitializeSpec
		method, other string
	}{
		{"标准 session/delete", fakeacp.InitializeSpec{}, kiro.MethodSessionDelete, kiro.MethodKiroSessionDelete},
		{"扩展 _kiro/session/delete", fakeacp.InitializeSpec{Delete: fakeacp.Bool(false)}, kiro.MethodKiroSessionDelete, kiro.MethodSessionDelete},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sc := harnessSessionScenario(id)
			sc.Initialize = c.init
			h := harnessNew(t, sc)
			cwd := h.cwdOf(id)
			sub := h.subscribe(h.native(id))

			res, err := controlTestControl(h, id, actionDelete, nil, "")
			if err != nil {
				t.Fatalf("delete 失败：%v", err)
			}
			if !res.OK || res.Action != actionDelete || res.ThreadID != id {
				t.Errorf("delete 应返回 OK，实际为 %+v", res)
			}
			log := h.log()
			if log.Count(c.method) != 1 || log.Count(c.other) != 0 {
				t.Errorf("delete 应调用一次 %s、不调用 %s，实际请求序列为 %v", c.method, c.other, log.Methods())
			}
			if len(log.Unadvertised()) != 0 {
				t.Errorf("只应调用已公布的方法：%v", log.Unadvertised())
			}
			if info, _ := h.world.Session(id); !info.Deleted {
				t.Errorf("Fake 中的会话应已删除")
			}
			if rec, ok := h.a.cachedSession(id); ok {
				t.Errorf("删除之后缓存中不应再有会话记录：%+v", rec)
			}

			ev := sub.waitFor("session.deleted", func(e pluginbridge.PluginEvent) bool { return e.Type == eventSessionDeleted })
			hint := controlTestHint(ev)
			if hint["change"] != hintChangeDeleted || hint["title"] != "测试会话 1" || hint["cwd"] != cwd || hint["native_session_id"] != id {
				t.Errorf("session_hint 应为删除前的完整记录且 change 为 deleted，实际为 %v", hint)
			}
			if native, _ := ev.Payload[payloadNativeSession].(map[string]any); native["cwd"] != cwd || native["native_session_id"] != id {
				t.Errorf("session.deleted 的 native_session 应带会话的工作目录，实际为 %v", native)
			}
			controlTestNoLoad(t, h, "delete")
		})
	}
}

// 覆盖：需求 19.4（会话有 Active_Turn 时返回 code 为 session_busy 的错误，不删除该会话；Turn 结束后可以删除）
func TestControlSessionDeleteBusy(t *testing.T) {
	const id = controlTestSession
	h := harnessNew(t, controlTestRunningScenario())
	turn := h.prompt(id, "开始一个长任务")

	mark := h.mark()
	_, err := controlTestControl(h, id, actionDelete, nil, "")
	if code := bridgeserver.CodeOf(err); code != bridgeserver.CodeSessionBusy || !errors.Is(err, kiro.ErrSessionBusy) {
		t.Errorf("有 Active_Turn 时 delete 应返回 session_busy，实际 code=%s err=%v", code, err)
	}
	if reqs := h.requestsSince(mark); len(reqs) != 0 {
		t.Errorf("忙会话的 delete 不应调用 Kiro CLI，Fake 收到了 %s", reqs[0].Method)
	}
	if info, _ := h.world.Session(id); info.Deleted {
		t.Errorf("忙会话不应被删除")
	}

	h.world.OpenGate(controlTestGate)
	h.waitTurn(turn)
	h.waitReleased(id)
	if _, err := controlTestControl(h, id, actionDelete, nil, ""); err != nil {
		t.Errorf("Turn 结束后 delete 应成功：%v", err)
	}
	if info, _ := h.world.Session(id); !info.Deleted {
		t.Errorf("Turn 结束后的 delete 应删除会话")
	}
}
