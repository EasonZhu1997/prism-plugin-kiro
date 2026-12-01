package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// permissionReplies 返回 mark 之后插件对 session/request_permission 的回复。
func permissionReplies(log *fakeacp.Log, m recMark) []fakeacp.Record {
	var out []fakeacp.Record
	for _, r := range recordsSince(log, m) {
		if r.Kind == fakeacp.KindReplyIn && r.Method == "session/request_permission" {
			out = append(out, r)
		}
	}
	return out
}

// jsonEqual 比较两段 JSON 的值是否相同。
func jsonEqual(a json.RawMessage, b string) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// 覆盖：需求 16.1、16.2、16.3、16.4、16.5、16.7、16.9、10.1、10.2、9.6（Supervised 会话中的审批：事件、详情、
// 只回复 outcome、approval.resolve、Turn 结束后审批移除、重复回复返回 control_target_stale、Turn 结束后关闭会话）。
func (d *driver) stepApproval(c *checker) error {
	m := d.recMark()
	evMark := d.plugin.mark()
	runID := d.send(c, d.sessA, "conformance-msg-a2", tagApproval+" 请写入一致性测试文件")
	if runID == "" {
		return errStop
	}
	appr, ok := d.waitSubEvent(evMark, d.subA, 15*time.Second, func(e event) bool {
		return e.pluginType() == "approval.required" && e.sessionID() == d.sidA
	})
	if !c.check(ok, "会话为 Supervised 时，工具调用之前订阅应收到 approval.required（需求 16.1）") {
		return errStop
	}
	p := appr.payload()
	apprID := str(p["approval_request_id"])
	c.check(str(appr.Event["status"]) == "waiting_approval", "approval.required 的 status 应为 waiting_approval（需求 16.1），实际为 %q", str(appr.Event["status"]))
	c.check(apprID != "", "approval.required 应带 approval_request_id（需求 16.1）")
	c.check(str(p["title"]) != "" && str(p["description"]) != "", "approval.required 的 payload 应带工具标题（title）与说明（description）（需求 16.1）：%s", clip(jsonText(p), 300))
	var actions [][2]string
	for _, a := range asList(p["actions"]) {
		actions = append(actions, [2]string{str(asObj(a)["id"]), str(asObj(a)["label"])})
	}
	c.check(reflect.DeepEqual(actions, approvalActions), "审批动作应只来自请求的 Permission_Option（id 为 optionId，label 为 name，需求 16.2）：应为 %v，实际为 %v", approvalActions, actions)
	snap := asObj(p["detail_snapshot"])
	c.check(str(asObj(snap["approval"])["approval_request_id"]) == apprID, "approval.required 应带含该审批的 detail_snapshot：%s", clip(jsonText(snap["approval"]), 200))

	detail, _, err := d.readDetail(d.sessA)
	if c.check(err == nil, "审批待处理时 readDetail 失败：%v", err) {
		c.check(str(detail["status"]) == "waiting_approval", "审批待处理时详情的 status 应为 waiting_approval（需求 16.3），实际为 %q", str(detail["status"]))
		c.check(str(asObj(detail["approval"])["approval_request_id"]) == apprID, "审批待处理时详情应展示该审批（需求 16.3）：%s", clip(jsonText(detail["approval"]), 200))
	}
	resolveSince := d.plugin.mark()
	resolve := func(action string) (response, error) {
		resp, _, err := d.plugin.call("adapter.resolveApproval", obj{
			"prism_conversation_id": "conformance-conversation-a", "plugin_id": pluginID, "session": d.sessA,
			"approval_request_id": apprID, "action_id": action, "source_device": sourceDevice,
			"metadata": obj{"request_id": "conformance-resolve-" + action},
		}, d.budget(callTimeout))
		return resp, err
	}
	resp, err := resolve("accept")
	if !c.check(err == nil && resp.OK, "resolveApproval 选择 accept 应成功（需求 16.4）：%v %s", err, resp.errText()) {
		return errStop
	}
	_, ok = d.waitSubEvent(resolveSince, d.subA, 5*time.Second, func(e event) bool {
		return e.pluginType() == "approval.resolve" && str(e.payload()["approval_request_id"]) == apprID
	})
	c.check(ok, "resolveApproval 之后订阅应收到该审批的 approval.resolve（需求 16.4）")
	term, err := d.waitRun(d.sessA, runID, 60*time.Second)
	if err != nil {
		return err
	}
	d.checkTerminal(c, term, "run.completed", "completed", runID, d.sidA)

	log, err := d.records()
	if err != nil {
		return err
	}
	replies := permissionReplies(log, m)
	if c.check(len(replies) == 1, "插件应只回复一次 session/request_permission，实际 %d 次", len(replies)) {
		c.check(len(replies[0].Error) == 0 && jsonEqual(replies[0].Result, `{"outcome":{"outcome":"selected","optionId":"accept"}}`),
			`审批回复应只含 {"outcome":{"outcome":"selected","optionId":"accept"}}（需求 16.4、16.5），实际为 %s`, string(replies[0].Result))
	}
	c.check(len(requestsSince(log, m, "session/load", d.sidA)) >= 1, "向未打开的会话 send 应先 session/load（需求 10.1）")

	after, _, err := d.readDetail(d.sessA)
	if c.check(err == nil, "Turn 结束后 readDetail 失败：%v", err) {
		c.check(!nonEmpty(after["approval"]) && str(after["status"]) != "waiting_approval", "Turn 结束后详情不应再有待处理的审批（需求 16.9）：%s", clip(jsonText(after["approval"]), 200))
	}
	resp, err = resolve("accept")
	c.check(err == nil && isStale(resp), "再次回复已处理的审批应返回以 control_target_stale: 开头的错误（需求 16.7）：%v %s", err, resp.errText())
	if log, err := d.records(); err == nil {
		c.check(len(permissionReplies(log, m)) == 1, "已处理的审批不应再次回复 Kiro_CLI（需求 16.7）")
	}
	d.expectReleased(c, d.sidA, m, "审批 Turn 结束后")
	return nil
}

// 覆盖：需求 15.1、15.2、15.3、15.4、14.4、13.10、9.6（中断进行中的 Turn；空闲时 interrupt 不访问 Kiro）。
func (d *driver) stepInterrupt(c *checker) error {
	m := d.recMark()
	evMark := d.plugin.mark()
	runID := d.send(c, d.sessA, "conformance-msg-a3", tagLong+" 请慢慢数数")
	if runID == "" {
		return errStop
	}
	_, ok := d.waitSubEvent(evMark, d.subA, 10*time.Second, func(e event) bool {
		return e.sessionID() == d.sidA && str(e.Event["status"]) == "running"
	})
	c.check(ok, "长任务开始后订阅应收到 status 为 running 的进度事件（需求 13.1）")
	mi := d.recMark()
	_, elapsed, err := d.callOK("adapter.interrupt", obj{"session": d.sessA, "task_id": runID}, 10*time.Second)
	if err != nil {
		return err
	}
	c.check(elapsed <= 2*time.Second, "interrupt 应在 2 秒内返回（需求 15.2），实际 %.1f 秒", elapsed.Seconds())
	term, err := d.waitRun(d.sessA, runID, 30*time.Second)
	if err != nil {
		return err
	}
	d.checkTerminal(c, term, "run.interrupted", "interrupted", runID, d.sidA)
	log, err := d.records()
	if err != nil {
		return err
	}
	cancels := 0
	for _, r := range recordsSince(log, mi) {
		if r.Kind == fakeacp.KindNotifyIn && r.Method == "session/cancel" && r.SessionID == d.sidA {
			cancels++
		}
	}
	c.check(cancels >= 1, "interrupt 应向 Kiro 发送 session/cancel 通知（需求 15.1）")
	_, ok = d.waitSubEvent(evMark, d.subA, 5*time.Second, func(e event) bool {
		return e.pluginType() == "run.interrupted" && e.runID() == runID
	})
	c.check(ok, "订阅应收到该 Turn 的 run.interrupted（需求 13.10）")
	d.expectReleased(c, d.sidA, m, "被中断的 Turn 结束后")

	m = d.recMark()
	_, elapsed, err = d.callOK("adapter.interrupt", obj{"session": d.sessA, "task_id": ""}, 10*time.Second)
	if err != nil {
		return fmt.Errorf("空闲会话的 interrupt 应直接返回成功（需求 15.4）：%v", err)
	}
	c.check(elapsed <= 2*time.Second, "空闲会话的 interrupt 应在 2 秒内返回，实际 %.1f 秒", elapsed.Seconds())
	time.Sleep(300 * time.Millisecond)
	if log, err := d.records(); err == nil {
		for _, r := range recordsSince(log, m) {
			if (r.Kind == fakeacp.KindRequest || r.Kind == fakeacp.KindNotifyIn) && r.SessionID == d.sidA {
				c.fail("空闲会话的 interrupt 不应向 Kiro 发送请求（需求 15.4），Fake 收到了 %s", r.Method)
			}
		}
	}
	return nil
}

// 覆盖：需求 19.3、19.6（delete 调用已公布的删除方法并推送 session_hint.change 为 deleted 的 session.deleted；不加载会话）。
func (d *driver) stepDelete(c *checker) error {
	m := d.recMark()
	evMark := d.plugin.mark()
	res, err := d.callObj("adapter.controlSession", obj{"session": d.sessA, "action": "delete"})
	if err != nil {
		return err
	}
	c.check(res["ok"] == true, "delete 应返回 ok 为 true（需求 19.6）：%s", jsonText(res))
	if log, err := d.records(); err == nil {
		n := len(requestsSince(log, m, "session/delete", d.sidA)) + len(requestsSince(log, m, "_kiro/session/delete", d.sidA))
		c.check(n == 1, "delete 应调用一次 session/delete 或 _kiro/session/delete（需求 19.3），实际 %d 次", n)
	}
	_, ok := d.waitSubEvent(evMark, d.subA, 10*time.Second, func(e event) bool {
		return e.pluginType() == "session.deleted" && e.sessionID() == d.sidA && str(asObj(e.payload()["session_hint"])["change"]) == "deleted"
	})
	c.check(ok, "delete 之后订阅应收到 session_hint.change 为 deleted 的 session.deleted（需求 19.6）")
	hint, err := d.listHint(d.sidA)
	if err != nil {
		return err
	}
	c.check(hint == nil, "删除之后会话列表不应再包含会话 A")
	d.expectNotLoaded(c, d.sidA, m, "delete")
	return nil
}

// 覆盖：需求 9.8、4.12（空闲时没有打开的会话；unsubscribe 与 adapter.close 成功；插件在关闭 stdin 后退出）。
func (d *driver) stepClose(c *checker) error {
	var open []string
	deadline := time.Now().Add(d.budget(5 * time.Second))
	for {
		log, err := d.records()
		if err != nil {
			return err
		}
		if open = log.OpenSessions(); len(open) == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	c.check(len(open) == 0, "插件空闲时不应持有任何会话（需求 9.8），Fake 中仍打开的会话：%v", open)
	if _, _, err := d.callOK("adapter.unsubscribe", obj{"subscription_id": d.subA}, callTimeout); err != nil {
		c.fail("%v", err)
	}
	if _, _, err := d.callOK("adapter.close", obj{}, 10*time.Second); err != nil {
		c.fail("%v", err)
	}
	d.closed = true
	c.check(d.plugin.stop(10*time.Second), "adapter.close 之后关闭 stdin，插件应在 10 秒内退出")
	return nil
}

// 覆盖：需求 5.6、4.1、4.2、4.3、4.7、9.3、8.1、17.10，以及 real_smoke.py 的插件日志约定（全部调用只用已公布的方法；
// 每次打开都以 session/close 关闭；kiro-cli 以 acp --agent-engine=v3 启动且只有一个；initialize 参数；不调用 authenticate；
// session/load、session/list 与 _kiro/session/history 的参数；每次 session/new、session/load、session/close 都有 stderr 日志）。
func (d *driver) stepRecords(c *checker) error {
	log, err := d.finalRecords()
	if err != nil {
		return err
	}
	for _, r := range log.Unadvertised() {
		c.fail("插件调用了 Kiro 未公布的方法 %s（需求 5.6）", r.Method)
	}
	for _, s := range log.UnpairedOpens() {
		how := "直到最后仍未关闭"
		if s.Closed {
			how = "以 " + nonEmptyText(s.Close.Method, "进程退出") + " 关闭"
		}
		c.fail("会话 %s 经 %s 打开后没有以 session/close 关闭（%s；需求 9.6–9.8、4.12）", s.SessionID, s.Open.Method, how)
	}
	c.check(log.Count("authenticate") == 0, "插件不应调用 authenticate（需求 4.7）")
	c.check(log.Count("_kiro/configuration/getState") == 0, "插件不应调用 _kiro/configuration/getState（设计：其中没有模型与模式目录）")
	var acp []fakeacp.Record
	for _, s := range log.Starts() {
		if len(s.Args) > 0 && s.Args[0] == "acp" {
			acp = append(acp, s)
		}
	}
	if c.check(len(acp) == 1, "整个运行中应只启动一个 kiro-cli acp 进程（需求 4.2），实际 %d 个", len(acp)) {
		c.check(reflect.DeepEqual(acp[0].Args, []string{"acp", "--agent-engine=v3"}), "kiro-cli 的启动参数应为 acp --agent-engine=v3（需求 4.1），实际为 %v", acp[0].Args)
	}
	inits := log.Calls("initialize")
	if c.check(len(inits) == 1, "应发送一次 initialize，实际 %d 次", len(inits)) {
		p := params(inits[0])
		c.check(fmt.Sprint(p["protocolVersion"]) == "1" && str(asObj(p["clientInfo"])["name"]) == "prism-plugin-kiro" && str(asObj(p["clientInfo"])["version"]) != "",
			"initialize 应声明 protocolVersion 为 1 与 clientInfo（名称 prism-plugin-kiro 及插件版本，需求 4.3），实际为 %s", clip(string(inits[0].Params), 200))
	}
	cwds := map[string]string{d.sidA: d.draftCwd, d.sidB: d.draftCwd}
	for _, s := range d.sc.Sessions {
		cwds[s.SessionID] = s.Cwd
	}
	for _, r := range log.Calls("session/load") {
		p := params(r)
		limit, _ := asObj(asObj(p["_meta"])["kiro"])["replayLimit"].(float64)
		c.check(limit >= 1, "session/load 应带 _meta.kiro.replayLimit（需求 17.10；设计 Session Lease Release），会话 %s 的请求为 %s", r.SessionID, clip(string(r.Params), 200))
		servers, isList := p["mcpServers"].([]any)
		c.check(isList && len(servers) == 0, "session/load 的 mcpServers 应为空数组（需求 9.3），会话 %s 的请求为 %s", r.SessionID, clip(string(r.Params), 200))
		if want, ok := cwds[r.SessionID]; ok {
			c.check(str(p["cwd"]) == want || samePath(str(p["cwd"]), want), "session/load 应传入 session/list 记录的 cwd %q（需求 9.3），实际为 %q", want, str(p["cwd"]))
		}
	}
	for _, r := range log.Calls("session/list") {
		c.check(str(params(r)["cwd"]) == "", "session/list 不应带 cwd（需求 8.1）：%s", clip(string(r.Params), 200))
	}
	for _, r := range log.Calls("_kiro/session/history") {
		c.check(str(params(r)["beforeMessageId"]) != "", "_kiro/session/history 必须带非空 beforeMessageId（需求 17.10）")
	}
	d.checkLeaseLogs(c, log)
	return nil
}

func nonEmptyText(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// finalRecords 等 fake 进程写完记录（插件退出后 fake 读到 stdin EOF 才退出），再读取全部记录。
func (d *driver) finalRecords() (*fakeacp.Log, error) {
	deadline := time.Now().Add(d.budget(5 * time.Second))
	for {
		log, err := d.records()
		if err != nil {
			return nil, err
		}
		exited := map[string]bool{}
		for _, r := range log.Exits() {
			exited[r.Proc] = true
		}
		done := true
		for _, s := range log.Starts() {
			if !exited[s.Proc] {
				done = false
			}
		}
		if done || time.Now().After(deadline) {
			return log, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// kiroStderrMarker 出现在插件转写的 Kiro CLI stderr 日志中；real_smoke.py 不把这类行当作会话打开与关闭的日志。
const kiroStderrMarker = "Kiro CLI 诊断输出"

// checkLeaseLogs 核对 real_smoke.py 依赖的插件日志约定：插件每次 session/new、session/load 与 session/close 成功后，
// 在 stderr 写一条同时含 method=<方法> 与 session_id=<会话 ID> 的日志。
func (d *driver) checkLeaseLogs(c *checker, log *fakeacp.Log) {
	type key struct{ method, sid string }
	want := map[key]int{}
	for _, r := range log.Records {
		switch {
		case r.Kind == fakeacp.KindOpen && (r.Method == "session/new" || r.Method == "session/load"):
			want[key{r.Method, r.SessionID}]++
		case r.Kind == fakeacp.KindClose && r.Method == "session/close":
			want[key{r.Method, r.SessionID}]++
		}
	}
	got := map[key]int{}
	for _, line := range d.plugin.stderrLines() {
		if strings.Contains(line, kiroStderrMarker) {
			continue
		}
		for k := range want {
			if strings.Contains(line, "method="+k.method) && strings.Contains(line, "session_id="+k.sid) {
				got[k]++
			}
		}
	}
	for k, n := range want {
		c.check(got[k] >= n, "插件 stderr 应在每次 %s 成功后写一条含 method=%s 与 session_id=%s 的日志（real_smoke.py 的插件日志约定）：Fake 记录 %d 次，日志 %d 条",
			k.method, k.method, k.sid, n, got[k])
	}
}
