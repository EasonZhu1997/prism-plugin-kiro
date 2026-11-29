package fakeacp

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// 覆盖：需求 21.1、21.2（示例场景 testdata/scenarios/example.json 可解析，并按一致性套件的顺序走完一遍：
// 列表、加载与历史、被占用的会话、新建会话、审批、中断、额度错误、重命名、删除与关闭）。
func TestExampleScenario(t *testing.T) {
	sc, err := LoadScenario(filepath.Join("testdata", "scenarios", "example.json"))
	if err != nil {
		t.Fatal(err)
	}
	w := MustWorld(sc)
	c := newClient(t, w)
	c.setPermission(acceptOnce)
	c.initialize()

	// 分页列表：3 个会话，每页 2 个。
	page1, _ := c.mustCall("session/list", map[string]any{})
	var p struct {
		Sessions   []json.RawMessage `json:"sessions"`
		NextCursor string            `json:"nextCursor"`
	}
	_ = json.Unmarshal(page1, &p)
	if len(p.Sessions) != 2 || p.NextCursor == "" {
		t.Fatalf("第一页 = %s", page1)
	}
	page2, _ := c.mustCall("session/list", map[string]any{"cursor": p.NextCursor})
	if !strings.Contains(string(page2), `"source":"remote"`) || strings.Contains(string(page2), "nextCursor") {
		t.Errorf("第二页 = %s", page2)
	}

	// 带 replayLimit 加载有两个 Turn 的会话，再沿游标读历史。
	res, replay := c.load("sess_00000005-0000-4000-8000-000000000005", "/workspace/example-1", 4)
	if !strings.Contains(string(res), "replayWindow") || len(replayOnly(replay)) == 0 {
		t.Errorf("replayLimit 加载应带 replayWindow：%s", res)
	}
	c.mustCall("session/close", map[string]any{"sessionId": "sess_00000005-0000-4000-8000-000000000005"})

	// 被 Kiro IDE 占用、Turn 进行中的会话：回放带合成收尾，prompt 被拒。
	_, replay = c.load("sess_00000006-0000-4000-8000-000000000006", "/workspace/example-2", 0)
	rp := replayOnly(replay)
	if len(rp) == 0 || kiroField(updateRaw(rp[len(rp)-1]), "boundarySource") != "recovered" {
		t.Errorf("回放末尾应是合成收尾")
	}
	if _, e, _ := c.call("session/prompt", textPrompt("sess_00000006-0000-4000-8000-000000000006", "你好")); e == nil || !strings.Contains(e.Message, "Kiro IDE") {
		t.Errorf("被占用会话的 prompt 应被拒绝：%+v", e)
	}
	c.mustCall("session/close", map[string]any{"sessionId": "sess_00000006-0000-4000-8000-000000000006"})

	// 新建会话、切到 Supervised 后触发审批。
	sid := c.newSession("/workspace/project", map[string]any{"modelId": "claude-sonnet-4.5", "effortLevel": "high"})
	c.mustCall("session/set_config_option", map[string]any{"sessionId": sid, "configId": "autopilot", "value": "off"})
	if res, _ := c.mustCall("session/prompt", textPrompt(sid, "[审批] 写文件")); string(res) != `{"stopReason":"end_turn"}` {
		t.Errorf("审批 Turn 的响应 = %s", res)
	}
	if n := len(w.Log().PermissionReplies()); n != 1 {
		t.Errorf("审批回复次数 = %d", n)
	}

	// 长任务被中断。
	mark := c.mark()
	c.send(map[string]any{"jsonrpc": "2.0", "id": 990, "method": "session/prompt", "params": textPrompt(sid, "[长任务]")})
	c.waitKind(mark, "agent_message_chunk")
	c.notify("session/cancel", map[string]any{"sessionId": sid})
	c.waitUntil(callTimeout, "cancelled 响应", func(inbox []tmsg, _ bool) bool {
		for _, m := range inbox[mark:] {
			if m.isResponse() && string(m.ID) == "990" {
				return string(m.Result) == `{"stopReason":"cancelled"}`
			}
		}
		return false
	})

	// 额度用尽。
	if _, e, _ := c.call("session/prompt", textPrompt(sid, "[额度]")); e == nil || !strings.Contains(mustString(e.Data), "UsageLimitReachedError") {
		t.Errorf("额度错误 = %+v", e)
	}

	c.mustCall("_kiro/session/rename", map[string]any{"sessionId": sid, "title": "示例会话"})
	c.mustCall("session/close", map[string]any{"sessionId": sid})
	c.mustCall("_kiro/session/delete", map[string]any{"sessionId": sid})

	log := w.Log()
	if got := log.OpenSessions(); len(got) != 0 {
		t.Errorf("结束时仍打开的会话 = %v", got)
	}
	if got := log.UnpairedOpens(); len(got) != 0 {
		t.Errorf("没有以 session/close 配对的打开 = %+v", got)
	}
	if got := log.Unadvertised(); len(got) != 0 {
		t.Errorf("调用了未公布的方法 = %+v", got)
	}
	if got := log.Count("authenticate"); got != 0 {
		t.Errorf("不应调用 authenticate")
	}
	if !strings.Contains(c.stderrText(), "running as Administrator") {
		t.Errorf("示例场景应输出提权警告")
	}
}

func mustString(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}
