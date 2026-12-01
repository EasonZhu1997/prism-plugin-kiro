package main

import (
	"fmt"
	"slices"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// 设计文档 Manifest 一节的 capabilities：插件实现的方法声明为 true，未实现的声明为 false（需求 2.9、7.10）。
var (
	capsTrue = []string{
		"native_visible_input", "native_visible_output", "can_attach_session", "can_start_session_with_message",
		"can_open_draft", "can_list_sessions", "can_read_history", "can_interrupt", "can_approval",
		"can_forward_sync", "can_reverse_sync", "can_wait_run", "can_control_session",
	}
	capsFalse = []string{"can_plugin_wide_watch", "can_read_status", "can_open_managed_terminal"}
)

// 覆盖：需求 7.1、7.2、7.3、7.6、7.7、7.8、7.9、7.10、6.5（probe 在 10 秒内返回并最终就绪；诊断与能力声明；
// 未实现与未知的方法返回 ok=false）。
func (d *driver) stepProbe(c *checker) error {
	start := time.Now()
	var slowest time.Duration
	var cap obj
	for {
		resp, elapsed, err := d.plugin.call("adapter.probe", obj{}, d.budget(12*time.Second))
		if err != nil {
			return err
		}
		slowest = max(slowest, elapsed)
		if !resp.OK {
			return fmt.Errorf("adapter.probe 应总是成功响应（需求 7.11），实际 ok 为 false（%s）", resp.errText())
		}
		if cap, err = decodeObj(resp.Payload); err != nil {
			return fmt.Errorf("adapter.probe：%v", err)
		}
		diag := asObj(cap["diagnostics"])
		state := str(diag["state"])
		if cap["available"] == true && state == "ready" {
			break
		}
		switch state {
		case "not_installed", "incompatible", "needs_configuration":
			// 后端是可用且已登录的 fake-kiro-cli，这些状态不会自行恢复。
			return fmt.Errorf("adapter.probe 报告 %s/%s：%s %s（插件应经 PRISM_KIRO_CLI 找到 fake-kiro-cli，启动并初始化后就绪）",
				state, str(diag["code"]), str(diag["summary"]), str(diag["detail"]))
		}
		c.check(cap["available"] != true, "诊断为 %s 时 available 应为 false", state)
		c.check(str(cap["unavailable_reason"]) == str(diag["summary"]), "available 为 false 时 unavailable_reason 应与诊断 summary 一致（需求 7.9）：%q 与 %q",
			str(cap["unavailable_reason"]), str(diag["summary"]))
		c.check(hasHan(str(diag["summary"])) && hasHan(str(diag["detail"])), "非 ready 诊断应有中文 summary 与 detail（需求 7.8）：%s", jsonText(diag))
		c.check(slices.Contains(stringList(diag["actions"]), "recheck"), "非 ready 诊断的 actions 应含 recheck（需求 7.8）：%s", jsonText(diag["actions"]))
		if time.Since(start) > 30*time.Second {
			return fmt.Errorf("adapter.probe 在 30 秒内没有就绪（最后为 %s/%s：%s）", state, str(diag["code"]), str(diag["summary"]))
		}
		time.Sleep(200 * time.Millisecond)
	}
	c.check(slowest <= 10*time.Second, "每次 adapter.probe 都应在 10 秒内返回（需求 7.1），最慢 %.1f 秒", slowest.Seconds())
	c.check(str(cap["plugin_id"]) == pluginID, "probe 的 plugin_id 应为 kiro，实际为 %q", str(cap["plugin_id"]))
	c.check(str(cap["integration_mode"]) == "protocol-native", "integration_mode 应为 protocol-native（需求 7.10），实际为 %q", str(cap["integration_mode"]))
	diag := asObj(cap["diagnostics"])
	c.check(str(diag["code"]) == "ready", "ready 诊断的 code 应为 ready，实际为 %q", str(diag["code"]))
	c.check(str(diag["component"]) == "Kiro CLI", "诊断的 component 应为 Kiro CLI（需求 7.6），实际为 %q", str(diag["component"]))
	c.check(str(diag["actual_version"]) == d.sc.Version, "诊断的 actual_version 应为 kiro-cli --version 给出的 %s（需求 7.6），实际为 %q", d.sc.Version, str(diag["actual_version"]))
	facts := asObj(diag["facts"])
	c.check(facts["installed"] == true && facts["running"] == true && facts["transport_reachable"] == true && str(facts["transport"]) == "acp",
		"ready 诊断的 facts 应为 installed、running、transport_reachable 为 true，transport 为 acp（需求 7.7），实际为 %s", jsonText(facts))
	for _, k := range capsTrue {
		c.check(cap[k] == true, "能力标志 %s 应为 true（设计的 Manifest capabilities），实际为 %v", k, cap[k])
	}
	for _, k := range capsFalse {
		c.check(cap[k] == false, "能力标志 %s 应为 false（插件不实现对应方法），实际为 %v", k, cap[k])
	}

	resp, _, err := d.plugin.call("adapter.readStatus", obj{"session": d.nativeOf(sessHistory), "run_id": ""}, d.budget(callTimeout))
	c.check(err == nil && !resp.OK, "未实现的 adapter.readStatus 应返回 ok 为 false（需求 6.5）：%v %s", err, resp.errText())
	resp, _, err = d.plugin.call("adapter.conformanceUnknownMethod", obj{}, d.budget(callTimeout))
	c.check(err == nil && !resp.OK, "未知方法应返回 ok 为 false（需求 6.5）：%v %s", err, resp.errText())
	return nil
}

// stringList 返回字符串数组中的字符串。
func stringList(v any) []string {
	var out []string
	for _, item := range asList(v) {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// 覆盖：需求 7.12（discover 返回 Plugin_ID、Surface、Endpoint 与中文 Detail，已收到 Initialize_Result 时 Verified 为 true）。
func (d *driver) stepDiscover(c *checker) error {
	m, err := d.callObj("adapter.discover", obj{})
	if err != nil {
		return err
	}
	c.check(str(m["plugin_id"]) == pluginID, "discover 的 plugin_id 应为 kiro，实际为 %q", str(m["plugin_id"]))
	c.check(m["verified"] == true, "已收到 Initialize_Result 后 discover 的 verified 应为 true：%s", jsonText(m))
	c.check(str(m["surface"]) != "", "discover 应给出 surface：%s", jsonText(m))
	c.check(str(m["endpoint"]) != "", "discover 应给出 endpoint：%s", jsonText(m))
	c.check(hasHan(str(m["detail"])), "discover 应给出中文 detail，实际为 %q", str(m["detail"]))
	return nil
}

// 覆盖：需求 8.1、8.2、8.3、8.4、8.5、8.10（分页读全、只映射本机会话、字段映射、Active 判定、不加载会话）。
func (d *driver) stepListSessions(c *checker) error {
	m := d.recMark()
	resp, _, err := d.callOK("adapter.listSessions", obj{}, callTimeout)
	if err != nil {
		return err
	}
	list, err := decodeList(resp.Payload)
	if err != nil {
		return fmt.Errorf("adapter.listSessions：%v", err)
	}
	byID := map[string]obj{}
	for _, item := range list {
		h := asObj(item)
		if !c.check(h != nil, "listSessions 的条目应为对象：%s", jsonText(item)) {
			continue
		}
		id := str(h["native_session_id"])
		byID[id] = h
		c.check(str(h["plugin_id"]) == pluginID, "会话 %s 的 plugin_id 应为 kiro，实际为 %q", id, str(h["plugin_id"]))
	}
	known := map[string]bool{}
	for i := range d.sc.Sessions {
		spec := &d.sc.Sessions[i]
		known[spec.SessionID] = true
		h := byID[spec.SessionID]
		if spec.Source == "remote" {
			c.check(h == nil, "来源为 remote 的会话 %s 不应出现在 listSessions 中（需求 8.2）", spec.SessionID)
			continue
		}
		if !c.check(h != nil, "listSessions 缺少本机会话 %s（应不带 cwd 调用 session/list 并沿 nextCursor 读完全部分页，需求 8.1）", spec.SessionID) {
			continue
		}
		d.checkHint(c, h, spec)
	}
	for id := range byID {
		c.check(known[id], "listSessions 出现了场景之外的会话 %q", id)
	}
	d.expectNotLoaded(c, "", m, "listSessions")
	log, err := d.records()
	if err != nil {
		return err
	}
	calls := requestsSince(log, m, "session/list", "")
	c.check(len(calls) >= 3, "场景的会话分 3 页返回，listSessions 应调用 session/list 至少 3 次（需求 8.1），实际 %d 次", len(calls))
	return nil
}

// checkHint 核对一个 NativeSessionHint 与场景中的会话（需求 8.2、8.3、8.4）。
func (d *driver) checkHint(c *checker, h obj, spec *fakeacp.SessionSpec) {
	id := spec.SessionID
	c.check(str(h["native_thread_id"]) == id, "会话 %s 的 native_thread_id 应与 native_session_id 相同，实际为 %q", id, str(h["native_thread_id"]))
	c.check(str(h["cwd"]) == spec.Cwd, "会话 %s 的 cwd 应为 %q，实际为 %q", id, spec.Cwd, str(h["cwd"]))
	c.check(str(h["title"]) == spec.Title, "会话 %s 的 title 应为 %q，实际为 %q", id, spec.Title, str(h["title"]))
	c.check(sameTime(str(h["last_activity_at"]), spec.UpdatedAt), "会话 %s 的 last_activity_at 应为 updatedAt %s，实际为 %q", id, spec.UpdatedAt, str(h["last_activity_at"]))
	meta := asObj(h["metadata"])
	mode := spec.Mode
	if mode == "" {
		mode = d.defaultMode()
	}
	c.check(str(meta["agent_mode"]) == mode, "会话 %s 的 metadata.agent_mode 应为 %q（需求 8.3），实际为 %s", id, mode, jsonText(meta))
	c.check(str(meta["source"]) == "local", "会话 %s 的 metadata.source 应为 local（需求 8.3），实际为 %s", id, jsonText(meta))
	active := spec.Status == "in_progress" || spec.Status == "waiting_on_user"
	c.check(h["active"] == active, "会话 %s 的 status 为 %q，active 应为 %v（需求 8.4），实际为 %v", id, spec.Status, active, h["active"])
}

// 覆盖：需求 8.7、8.8、8.9、8.10（attachSession 与 conversation.select 的结果、会话不存在时的 control_target_stale、不加载会话）。
func (d *driver) stepAttachSelect(c *checker) error {
	spec := d.spec(sessHistory)
	m := d.recMark()
	attach := func(id, cwd string) (response, error) {
		resp, _, err := d.plugin.call("adapter.attachSession", obj{
			"prism_conversation_id": "conformance-conversation-1", "plugin_id": pluginID, "native_session_id": id,
			"native_thread_id": id, "cwd": cwd, "source_device": sourceDevice, "metadata": obj{},
		}, d.budget(callTimeout))
		return resp, err
	}
	resp, err := attach(spec.SessionID, spec.Cwd)
	if err != nil {
		return err
	}
	if c.check(resp.OK, "attachSession 应成功：%s", resp.errText()) {
		att, err := decodeObj(resp.Payload)
		if err != nil {
			return fmt.Errorf("adapter.attachSession：%v", err)
		}
		c.check(str(att["native_session_id"]) == spec.SessionID, "attachSession 应返回同一会话（需求 8.8），实际为 %q", str(att["native_session_id"]))
		c.check(str(att["cwd"]) == spec.Cwd, "attachSession 返回的 cwd 应为会话工作目录 %q（需求 8.8），实际为 %q", spec.Cwd, str(att["cwd"]))
	}
	sel, err := d.callObj("adapter.controlSession", obj{"session": d.nativeOf(sessHistory), "action": "conversation.select"})
	if err != nil {
		c.fail("%v", err)
	} else {
		c.check(sel["ok"] == true && str(sel["thread_id"]) == spec.SessionID && asObj(sel["details"])["selected"] == true,
			"conversation.select 应返回 ok、thread_id 为该会话、details.selected 为 true（需求 8.7），实际为 %s", jsonText(sel))
	}
	resp, err = attach(sessMissing, "/workspace/conformance-missing")
	c.check(err == nil && isStale(resp), "attachSession 指定不存在的会话时应返回以 control_target_stale: 开头的错误（需求 8.9）：%v %s", err, resp.errText())
	missing := obj{"plugin_id": pluginID, "native_session_id": sessMissing, "native_thread_id": sessMissing, "cwd": "/workspace/conformance-missing"}
	resp, _, err = d.plugin.call("adapter.controlSession", obj{"session": missing, "action": "conversation.select"}, d.budget(callTimeout))
	c.check(err == nil && isStale(resp), "conversation.select 指定不存在的会话时应返回以 control_target_stale: 开头的错误（需求 8.9）：%v %s", err, resp.errText())
	d.expectNotLoaded(c, "", m, "attachSession 与 conversation.select")
	return nil
}
