package main

import "time"

// 本文件实现 _session/steer 与 _session/steer/clear 的探测。Kiro CLI 3.7.0 与 3.8.0 实测都不在
// Extension_Method_List 中公布这两个方法，但内置引擎（@kiro/agent 的 acp-server.js）会处理它们，并且只有持有
// 会话写入租约（Session_Lease）的进程才能调用成功。不论是否公布，探针都调用它们，记录中的 advertised 标出公布情况。
// 探针用它们记录两件事：
//
//   - 审批待处理时，持有会话的进程调用一次 _session/steer（短文本）：请求、响应与随后的更新。整个探针只在
//     这里发送一次 steer；它不是 prompt，不计入 prompt 上限。
//   - 不持有会话的进程调用 _session/steer/clear 时得到的会话占用错误（不发 prompt 就能看到
//     SessionHeldElsewhereError 的形状），以及持有方 session/close 之后同一调用能否成功（占用是否随 close 释放）。
//     steer/clear 只清空本进程中排队的引导消息，不写入会话正文，也不会产生 Turn。

// steerText 是审批待处理时投递的引导消息，固定且无害。
const steerText = "这是 prism-plugin-kiro 协议探测的引导消息，无需回应，请继续完成原来的任务。"

// steer 调用一次 _session/steer（参数与插件一致：sessionId 与 message），记录写入指定夹具。
func (s *scenario) steer(p *proc, step, id, text, fixture string) callResult {
	if !s.guard(step, "_session/steer", id) {
		return callResult{ex: &exchange{Outcome: "skipped"}}
	}
	adv := boolPtr(s.ext["_session/steer"])
	cr := s.do(p, step, "_session/steer", map[string]any{"sessionId": id, "message": text}, 30*time.Second, time.Second, adv)
	if fixture != "" {
		cr.ex.Fixture = fixture
	}
	return cr
}

// steerDuringTurn 在审批待处理时由持有会话的进程调用一次 _session/steer，记录结果与这段时间内收到的更新。
func (s *scenario) steerDuringTurn(t *turnState, phase string) map[string]any {
	from := time.Now()
	cr := s.steer(t.p, t.p.name+".session_steer_"+phase, t.sess.ID, steerText, "session_steer")
	t.windows = append(t.windows, turnWindow{name: "steer_" + phase, from: from, to: time.Now()})
	f := callSummary(cr)
	f["phase"] = phase
	f["pendingApprovals"] = len(t.pending)
	if cr.items != nil {
		f["notifications"] = summarizeNotifications(raws(cr.items), t.sess.ID)
	}
	s.rec.find("steer."+phase, f)
	say("%s：已调用 _session/steer（%s）→ %s", t.p.name, phase, cr.ex.Outcome)
	return f
}

// leaseProbe 调用一次需要写入租约的 _session/steer/clear，返回结果摘要；heldElsewhere 表示以
// SessionHeldElsewhereError 被拒（data.errorType）。
func (s *scenario) leaseProbe(p *proc, step, id string) map[string]any {
	if !s.guard(step, "_session/steer/clear", id) {
		return map[string]any{"outcome": "skipped"}
	}
	adv := boolPtr(s.ext["_session/steer/clear"])
	cr := s.do(p, step, "_session/steer/clear", map[string]any{"sessionId": id}, 30*time.Second, time.Second, adv)
	cr.ex.Fixture = "session_lease_probe"
	f := callSummary(cr)
	f["heldElsewhere"] = isHeldElsewhere(cr.ex.Error)
	if cr.ex.Error != nil {
		f["errorData"] = decodeAny(cr.ex.Error.Data)
	}
	if cr.items != nil {
		f["notifications"] = summarizeNotifications(raws(cr.items), id)
	}
	s.rec.find("leaseProbe."+step, f)
	return f
}

// isHeldElsewhere 判断错误是否为会话占用冲突（-32000，data.errorType 为 SessionHeldElsewhereError）。
func isHeldElsewhere(e *rpcError) bool {
	if e == nil {
		return false
	}
	return asString(asMap(decodeAny(e.Data))["errorType"]) == "SessionHeldElsewhereError"
}
