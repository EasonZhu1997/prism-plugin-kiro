package main

import (
	"fmt"
	"time"
)

// 本文件实现 _kiro/session/history 与 _kiro/session/rename 的探测：单次读取、按 beforeMessageId
// 分页遍历，以及把历史与回放写成便于比较的序列。消息 ID 在整个探针内按出现顺序编号为 m1、m2…，
// 不同进程、不同调用之间的编号可以直接比较。

// historyFixture 返回完成过 Turn 之后的历史调用所属的夹具。
func (s *scenario) historyFixture() string {
	if s.promptsSent > 0 {
		return "kiro_session_history_with_turns"
	}
	return ""
}

func (s *scenario) msgLabel(id string) string {
	if s.msgIdx == nil {
		s.msgIdx = map[string]string{}
	}
	if l, ok := s.msgIdx[id]; ok {
		return l
	}
	l := fmt.Sprintf("m%d", len(s.msgIdx)+1)
	s.msgIdx[id] = l
	return l
}

// historyCall 调用一次 _kiro/session/history；参数不被接受（-32602）时改用只含 sessionId 的参数再试一次。
func (s *scenario) historyCall(p *proc, step string, params map[string]any, fixture string) callResult {
	adv := boolPtr(s.ext["_kiro/session/history"])
	cr := s.do(p, step, "_kiro/session/history", params, 60*time.Second, 0, adv)
	if fixture != "" {
		cr.ex.Fixture = fixture
	}
	if cr.ex.Outcome == "rpc_error" && cr.ex.Error.Code == -32602 {
		cr = s.do(p, step+".minimal", "_kiro/session/history", map[string]any{"sessionId": params["sessionId"]}, 60*time.Second, 0, adv)
		if fixture != "" {
			cr.ex.Fixture = fixture
		}
	}
	return cr
}

// historyOnce 读取一次会话历史并返回摘要。
func (s *scenario) historyOnce(p *proc, step, id string, limit int, fixture string) map[string]any {
	if !s.guard(step, "_kiro/session/history", id) {
		return map[string]any{"outcome": "skipped"}
	}
	cr := s.historyCall(p, step, map[string]any{"sessionId": id, "limit": limit}, fixture)
	return s.historySummary(cr)
}

func (s *scenario) historySummary(cr callResult) map[string]any {
	f := map[string]any{"outcome": cr.ex.Outcome, "elapsedMs": cr.ex.ElapsedMs, "advertised": cr.ex.Advertised}
	if cr.ex.Error != nil {
		f["error"] = cr.ex.Error
	}
	if cr.ex.Outcome != "ok" {
		return f
	}
	ups := asSlice(cr.res["updates"])
	f["resultKeys"] = sortedKeys(cr.res)
	f["resultKeyPaths"] = keyPathsOf(cr.resAny)
	f["count"] = len(ups)
	f["hasMore"] = cr.res["hasMore"]
	f["sequence"] = s.historySequence(ups)
	if oldest := asString(cr.res["oldestLoadedMessageId"]); oldest != "" {
		f["oldestLoadedMessageId"] = s.msgLabel(oldest)
	}
	f["updates"] = summarizeUpdateObjects(ups)
	if len(cr.items) > 0 {
		f["notifications"] = summarizeNotifications(raws(cr.items), "")
	}
	return f
}

// historySequence 把一组 sessionUpdate 写成“类型#消息编号”的序列；带回放标记的写作 (replay)。
func (s *scenario) historySequence(ups []any) []string {
	var out []string
	for _, u := range ups {
		m := asMap(u)
		label := updateLabel(m)
		if id := messageIDOf(m); id != "" {
			label += "#" + s.msgLabel(id)
		}
		if path(m, "_meta", "kiro", "replay") == true {
			label += "(replay)"
		}
		out = append(out, label)
		if len(out) >= 300 {
			out = append(out, "…")
			break
		}
	}
	return out
}

// messageIDOf 返回更新携带的消息 ID（依次查找 _meta.kiro.messageId、messageId 与 _meta.messageId）。
func messageIDOf(m map[string]any) string {
	for _, v := range []any{path(m, "_meta", "kiro", "messageId"), m["messageId"], path(m, "_meta", "messageId")} {
		if id := asString(v); id != "" {
			return id
		}
	}
	return ""
}

// historyWalk 以固定的 limit 从最新一页开始，沿 oldestLoadedMessageId 用 beforeMessageId 向更早翻页。
func (s *scenario) historyWalk(p *proc, stepPrefix, id string, limit, maxPages int, fixture string) map[string]any {
	return s.historyWalkFrom(p, stepPrefix, id, "", limit, maxPages, fixture)
}

// historyWalkFrom 与 historyWalk 相同，但第一页就带上 beforeMessageId（为空时不带）。
func (s *scenario) historyWalkFrom(p *proc, stepPrefix, id, before string, limit, maxPages int, fixture string) map[string]any {
	var pages []map[string]any
	seen := map[string]bool{}
	for i := 1; i <= maxPages; i++ {
		step := fmt.Sprintf("%s.limit%d.page%d", stepPrefix, limit, i)
		if !s.guard(step, "_kiro/session/history", id) {
			break
		}
		params := map[string]any{"sessionId": id, "limit": limit}
		if before != "" {
			params["beforeMessageId"] = before
		}
		cr := s.historyCall(p, step, params, fixture)
		pg := s.historySummary(cr)
		pg["page"] = i
		if before != "" {
			pg["beforeMessageId"] = s.msgLabel(before)
		}
		delete(pg, "updates")
		pages = append(pages, pg)
		if cr.ex.Outcome != "ok" {
			break
		}
		next := asString(cr.res["oldestLoadedMessageId"])
		if cr.res["hasMore"] != true || next == "" || seen[next] {
			break
		}
		seen[next] = true
		before = next
	}
	return map[string]any{"limit": limit, "pages": pages}
}

// historyFull 在完成 Turn 之后读取历史：先不带游标，再分别以最近一次 turn_end 与用户消息的
// 消息 ID 作为 beforeMessageId 向更早翻页。
func (s *scenario) historyFull(p *proc, a *sessionInfo) {
	fx := s.historyFixture()
	f := map[string]any{
		"full":       s.historyOnce(p, p.name+".session_history_full", a.ID, 100, fx),
		"walkLimit1": s.historyWalk(p, p.name+".session_history_walk", a.ID, 1, 12, fx),
	}
	if s.lastTurnEndMsgID != "" {
		f["cursorTurnEnd"] = s.msgLabel(s.lastTurnEndMsgID)
		f["walkFromTurnEndLimit2"] = s.historyWalkFrom(p, p.name+".session_history_before_turn_end", a.ID, s.lastTurnEndMsgID, 2, 12, fx)
		f["fromTurnEndLimit100"] = s.historyBefore(p, p.name+".session_history_before_turn_end_limit100", a.ID, s.lastTurnEndMsgID, 100, fx)
	}
	if s.lastUserMsgID != "" {
		f["cursorUserMessage"] = s.msgLabel(s.lastUserMsgID)
		f["fromUserMessageLimit100"] = s.historyBefore(p, p.name+".session_history_before_user_message", a.ID, s.lastUserMsgID, 100, fx)
	}
	s.rec.find("history.full", f)
}

// historyBefore 以指定的 beforeMessageId 读取一页历史。
func (s *scenario) historyBefore(p *proc, step, id, before string, limit int, fixture string) map[string]any {
	if !s.guard(step, "_kiro/session/history", id) {
		return map[string]any{"outcome": "skipped"}
	}
	cr := s.historyCall(p, step, map[string]any{"sessionId": id, "beforeMessageId": before, "limit": limit}, fixture)
	f := s.historySummary(cr)
	f["beforeMessageId"] = s.msgLabel(before)
	return f
}

// replaySequence 把 session/load 期间收到的本会话更新写成与历史相同格式的序列。
func (s *scenario) replaySequence(items []inbound, id string) []string {
	var ups []any
	for _, it := range items {
		if it.msg.Method != "session/update" || sessionOf(it) != id {
			continue
		}
		ups = append(ups, path(decodeAny(it.msg.Params), "update"))
	}
	return s.historySequence(ups)
}

// rename 调用一次 _kiro/session/rename；参数不被接受（-32602）时改用 name 字段再试一次。
func (s *scenario) rename(p *proc, step, id, title string) map[string]any {
	if !s.guard(step, "_kiro/session/rename", id) {
		return map[string]any{"outcome": "skipped"}
	}
	adv := boolPtr(s.ext["_kiro/session/rename"])
	cr := s.do(p, step, "_kiro/session/rename", map[string]any{"sessionId": id, "title": title}, 30*time.Second, 2*time.Second, adv)
	if cr.ex.Outcome == "rpc_error" && cr.ex.Error.Code == -32602 {
		cr = s.do(p, step+".name", "_kiro/session/rename", map[string]any{"sessionId": id, "name": title}, 30*time.Second, 2*time.Second, adv)
	}
	f := map[string]any{"outcome": cr.ex.Outcome, "advertised": *adv, "result": cr.resAny, "elapsedMs": cr.ex.ElapsedMs}
	if cr.ex.Error != nil {
		f["error"] = cr.ex.Error
	}
	f["notifications"] = summarizeNotifications(raws(cr.items), id)
	s.rec.find("rename."+step, f)
	return f
}
