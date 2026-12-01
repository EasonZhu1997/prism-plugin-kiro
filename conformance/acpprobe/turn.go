package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// 本文件实现 prompt 场景：写出 session/prompt，处理流式更新与入站审批，必要时发送 session/cancel，
// 并在 Turn 进行中让另一个 kiro-cli 进程加载同一会话。整个探针至多发送 maxPrompts 个 prompt。

// turnSpec 描述一个 prompt 场景：内容、夹具名、期限与钩子。
type turnSpec struct {
	name      string // approval | cancel | image
	step      string
	fixture   string
	prompt    []any
	softLimit time.Duration // 到期仍未结束时发送 session/cancel
	hardLimit time.Duration // 发出 session/cancel 之后再等这么久，仍未结束就放弃等待
	notes     map[string]any
	// onPermission 处理本会话的入站审批（调用前已登记为待处理），负责回复或交给中断处理。
	onPermission func(t *turnState, req inbound)
	// onUpdate 在本会话的每条 session/update 之后调用，kind 为 sessionUpdate 类型。
	onUpdate func(t *turnState, kind string)
}

// turnWindow 是 Turn 进行中某项测试占用的时间段，用来统计这段时间内本进程收到的消息。
type turnWindow struct {
	name     string
	from, to time.Time
}

// turnState 记录一次 prompt 从写出到响应的全部观察。
type turnState struct {
	s        *scenario
	p        *proc
	sess     *sessionInfo
	spec     *turnSpec
	startAt  time.Time
	ended    atomic.Bool // prompt 的响应或错误已到达
	finished bool        // 已退出主循环，不再调用钩子

	firstAt         map[string]int64   // 各类消息第一次到达的时间（相对写出 prompt，毫秒）
	lastAt          map[string]int64   // 各类消息最后一次到达的时间（相对写出 prompt，毫秒）
	chunkTimes      map[string][]int64 // 回复与思考片段各自的到达时间，供进度事件合并参考
	counts          map[string]int
	firstUpdateType string
	firstUpdateAt   time.Time

	permSeen  int
	pending   []inbound
	perms     []map[string]any
	toolCalls map[string]map[string]any // toolCallId → 合并后的字段
	toolSeq   map[string][]string       // toolCallId → 依次收到的更新类型与状态

	cancelAt     time.Time
	cancelReason string
	afterCancel  map[string]int

	reply   strings.Builder
	thought strings.Builder
	windows []turnWindow
	notes   map[string]any

	resp       inbound
	endErr     error
	outcome    string
	stopReason string
}

func (t *turnState) ms(at time.Time) int64 { return at.Sub(t.startAt).Milliseconds() }

func (t *turnState) mark(label string, at time.Time) {
	if _, ok := t.firstAt[label]; !ok {
		t.firstAt[label] = t.ms(at)
	}
}

// ok 表示 prompt 得到了成功响应（不论 stopReason）。
func (t *turnState) ok() bool { return t != nil && t.outcome == "ok" }

func textBlock(text string) map[string]any { return map[string]any{"type": "text", "text": text} }

// updateLabel 返回 sessionUpdate 类型；session_info_update 附上 _meta.kiro.kind。
func updateLabel(upd map[string]any) string {
	label := asString(upd["sessionUpdate"])
	if label == "session_info_update" {
		if k := asString(path(upd, "_meta", "kiro", "kind")); k != "" {
			label += ":" + k
		}
	}
	return label
}

func (t *turnState) onInbound(n inbound) {
	if n.msg.Method != "session/update" || sessionOf(n) != t.sess.ID {
		return
	}
	upd := asMap(path(decodeAny(n.msg.Params), "update"))
	kind := asString(upd["sessionUpdate"])
	label := updateLabel(upd)
	t.mark(label, n.at)
	t.lastAt[label] = t.ms(n.at)
	if kind == "agent_message_chunk" || kind == "agent_thought_chunk" {
		t.chunkTimes[kind] = append(t.chunkTimes[kind], t.ms(n.at))
	}
	if t.firstUpdateAt.IsZero() {
		t.firstUpdateAt, t.firstUpdateType = n.at, label
	}
	// 历史游标只取 p1 自己完成的 Turn，避免被其他进程里被拒绝的 prompt 覆盖。
	if t.p.name == "p1" {
		switch label {
		case "session_info_update:turn_end":
			if id := asString(path(upd, "_meta", "kiro", "messageId")); id != "" {
				t.s.lastTurnEndMsgID = id
			}
		case "session_info_update:user_message_id_assigned":
			if id := asString(path(upd, "_meta", "kiro", "userMessageId")); id != "" {
				t.s.lastUserMsgID = id
			}
		}
	}
	t.counts[label]++
	// 按到达时间判断：钩子阻塞期间排队的消息虽然在发出 cancel 之后才处理，但到达得更早。
	if !t.cancelAt.IsZero() && n.at.After(t.cancelAt) {
		t.afterCancel[label]++
	}
	switch kind {
	case "agent_message_chunk":
		if t.reply.Len() < 8000 {
			t.reply.WriteString(asString(path(upd, "content", "text")))
		}
	case "agent_thought_chunk":
		if t.thought.Len() < 2000 {
			t.thought.WriteString(asString(path(upd, "content", "text")))
		}
	case "tool_call", "tool_call_update":
		id := asString(upd["toolCallId"])
		tc := t.toolCalls[id]
		if tc == nil {
			tc = map[string]any{}
			t.toolCalls[id] = tc
		}
		for k, v := range upd {
			if k != "sessionUpdate" {
				tc[k] = v
			}
		}
		step := kind
		if st := asString(upd["status"]); st != "" {
			step += ":" + st
		}
		if fr := asString(path(upd, "_meta", "kiro", "failureReason")); fr != "" {
			step += "(" + fr + ")"
		}
		t.toolSeq[id] = append(t.toolSeq[id], step)
	}
	if !t.finished && t.spec.onUpdate != nil {
		t.spec.onUpdate(t, kind)
	}
}

func (t *turnState) onPermission(req inbound) {
	t.permSeen++
	t.mark("session/request_permission", req.at)
	t.pending = append(t.pending, req)
	params := asMap(decodeAny(req.msg.Params))
	switch {
	case asString(params["sessionId"]) != t.sess.ID:
		t.answer(req, "", "不是本会话的审批")
	case t.finished:
		t.answer(req, "", "Turn 已结束")
	case !t.cancelAt.IsZero():
		t.answer(req, "", "中断之后到达")
	case t.spec.onPermission != nil:
		t.spec.onPermission(t, req)
	default:
		t.answer(req, "reject_once", "未设置审批策略")
	}
}

// answer 回复一个待处理审批：kind 为空时回复 cancelled，否则选择该种类的选项。每个审批只回复一次。
// allow_once 缺失时退回 reject_once，reject_once 缺失时回复 cancelled；从不选择 allow_always 或
// reject_always，避免写入持久的同意规则。
func (t *turnState) answer(req inbound, kind, why string) {
	idx := -1
	for i, r := range t.pending {
		if string(r.msg.ID) == string(req.msg.ID) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	t.pending = append(t.pending[:idx], t.pending[idx+1:]...)
	params := asMap(decodeAny(req.msg.Params))
	options := asSlice(params["options"])
	var chosen map[string]any
	switch kind {
	case "allow_once":
		chosen = pickOption(options, "allow_once", "reject_once")
	case "reject_once":
		chosen = pickOption(options, "reject_once")
	}
	result := map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	if chosen != nil {
		result = map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": asString(chosen["optionId"])}}
	}
	n := len(t.perms) + 1
	ex := t.s.replyPermission(t.p, fmt.Sprintf("%s.request_permission.reply%d", t.spec.step, n), req, result)
	ex.Note = why
	entry := map[string]any{
		"n":               n,
		"receivedAfterMs": t.ms(req.at),
		"replyDelayMs":    ex.ElapsedMs,
		"paramKeys":       sortedKeys(params),
		"toolCall":        params["toolCall"],
		"options":         options,
		"optionKinds":     optionKinds(options),
		"metaKiro":        path(params, "_meta", "kiro"),
		"reply":           result,
		"why":             why,
		"afterCancel":     !t.cancelAt.IsZero(),
		"replyOutcome":    ex.Outcome,
	}
	if chosen != nil {
		entry["chosenKind"] = chosen["kind"]
	}
	t.perms = append(t.perms, entry)
	say("%s：审批 #%d 已回复 %s（%s）", t.p.name, n, replyLabel(result), why)
}

func replyLabel(result map[string]any) string {
	o := asMap(result["outcome"])
	if id := asString(o["optionId"]); id != "" {
		return "selected/" + id
	}
	return asString(o["outcome"])
}

// cancel 先以 cancelled 回复全部待处理审批，再发送 session/cancel 通知（与插件 interrupt 的顺序一致）。
func (t *turnState) cancel(reason string) {
	if !t.cancelAt.IsZero() || t.finished {
		return
	}
	pendingAt := len(t.pending)
	for _, req := range append([]inbound(nil), t.pending...) {
		t.answer(req, "", "中断前以 cancelled 回复")
	}
	t.notes["pendingApprovalsAtCancel"] = pendingAt
	t.cancelReason = reason
	t.cancelAt = time.Now()
	ex := t.s.notifyStep(t.p, t.spec.step+".session_cancel", "session/cancel", map[string]any{"sessionId": t.sess.ID})
	ex.Fixture = t.spec.fixture
	ex.Note = reason
	say("%s：已发送 session/cancel（%s）", t.p.name, reason)
}

// dangerousRe 匹配探针不会批准的命令词。审批只在内容提到 acpprobe.txt 或 echo hello、
// 且不含这些词、涉及的绝对路径都在一次性项目目录内时才一次性允许。
var dangerousRe = regexp.MustCompile(`(?i)\b(rm|del|erase|rmdir|rd|remove-item|format|curl|wget|invoke-webrequest|invoke-restmethod|iwr|irm|sudo|runas|reg|set-executionpolicy|start-process|shutdown|taskkill|stop-process|kill|git|npm|npx|pip|mv|move|copy|cp|chmod|chown|icacls|takeown)\b|https?://|\.\.[\\/]`)

var (
	absPathRe         = regexp.MustCompile(`^(?:[A-Za-z]:[\\/]|\\\\|/)`)
	embeddedWinPathRe = regexp.MustCompile(`(?i)\b[a-z]:[\\/][^\s"'<>|;&]*`)
)

// fileKeys 是工具参数中表示目标文件或工作目录的键；这些键上的绝对路径必须在一次性项目目录内。
var fileKeys = map[string]bool{
	"path": true, "file": true, "filePath": true, "file_path": true, "filename": true, "target": true,
	"cwd": true, "workingDirectory": true, "working_directory": true, "directory": true, "dir": true,
}

// harmless 判断审批请求是否就是探针要求的那条无害命令。
func (t *turnState) harmless(req inbound) (bool, string) {
	params := asMap(decodeAny(req.msg.Params))
	tc := asMap(params["toolCall"])
	consent := asMap(path(params, "_meta", "kiro", "consent"))
	values := []any{tc["title"], tc["rawInput"], tc["locations"], consent["resource"], consent["triggeringResource"]}
	if prev := t.toolCalls[asString(tc["toolCallId"])]; prev != nil {
		values = append(values, prev["title"], prev["rawInput"], prev["locations"])
	}
	var parts []string
	outside := ""
	for _, v := range values {
		walkLeaves(v, "", func(p string, leaf any) {
			str := asString(leaf)
			if str == "" {
				return
			}
			parts = append(parts, str)
			if outside != "" {
				return
			}
			if fileKeys[lastSeg(p)] && absPathRe.MatchString(str) && !t.s.insideProject(str) {
				outside = str
				return
			}
			// 命令文本中嵌入的 Windows 绝对路径也必须在一次性项目目录内。
			for _, m := range embeddedWinPathRe.FindAllString(str, -1) {
				if !t.s.insideProject(strings.TrimRight(m, `.,)`)) {
					outside = m
					return
				}
			}
		})
	}
	text := strings.Join(parts, "\n")
	lower := strings.ToLower(text)
	if !strings.Contains(lower, "acpprobe") && !strings.Contains(lower, "echo hello") {
		return false, "审批内容没有提到 acpprobe.txt 或 echo hello"
	}
	if m := dangerousRe.FindString(text); m != "" {
		return false, "审批内容含有探针不批准的词：" + m
	}
	if outside != "" {
		return false, "审批涉及一次性项目目录之外的路径"
	}
	return true, "探针要求的无害命令"
}

// insideProject 判断路径是否位于一次性项目目录之内（含 8.3 短路径写法；文件尚不存在时展开其所在目录）。
func (s *scenario) insideProject(p string) bool {
	clean := filepath.Clean(p)
	candidates := []string{clean, longPath(clean), filepath.Join(longPath(filepath.Dir(clean)), filepath.Base(clean))}
	for _, c := range candidates {
		if isWithin(s.projDir, c) || isWithin(s.projDirLong, c) {
			return true
		}
	}
	return false
}

// runTurn 写出一个 prompt 并处理到响应为止；返回的 turnState 也写入 findings 的 turn.<name>。
func (s *scenario) runTurn(ctx context.Context, p *proc, sess *sessionInfo, spec *turnSpec) *turnState {
	t := &turnState{
		s: s, p: p, sess: sess, spec: spec,
		firstAt: map[string]int64{}, lastAt: map[string]int64{}, chunkTimes: map[string][]int64{},
		counts: map[string]int{}, afterCancel: map[string]int{},
		toolCalls: map[string]map[string]any{}, toolSeq: map[string][]string{}, notes: spec.notes,
	}
	if t.notes == nil {
		t.notes = map[string]any{}
	}
	if !s.guard(spec.step, "session/prompt", sess.ID) {
		t.outcome = "skipped"
		return t
	}
	if s.promptsSent >= s.promptLimit() {
		s.skip(spec.step, "session/prompt", fmt.Sprintf("已发送 %d 个 prompt，达到本轮上限（%d）", s.promptsSent, s.promptLimit()))
		t.outcome = "skipped"
		return t
	}
	p.drainNotify()
	for _, req := range drainPerms(p) {
		s.replyPermission(p, spec.step+".stale_permission", req, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
	}
	params := map[string]any{"sessionId": sess.ID, "prompt": spec.prompt}
	c := p.beginCapture()
	key, ch, startAt, err := p.send("session/prompt", params, 30*time.Second)
	// 写出失败也计入上限，宁可少发。
	s.promptsSent++
	t.startAt = startAt
	ex := &exchange{Step: spec.step, Proc: p.name, Kind: "call", Method: "session/prompt", Fixture: spec.fixture, Params: mustJSON(params), StartMs: s.rec.sinceMs(startAt)}
	if err != nil {
		ex.Outcome = "write_failed"
		ex.Note = err.Error()
		ex.Inbound = raws(p.endCapture(c))
		s.rec.add(ex)
		s.report(ex)
		t.outcome = ex.Outcome
		return t
	}
	say("%s 已发送第 %d 个 prompt（%s），最长等待约 %d 分钟", p.name, s.promptsSent, spec.name, int((spec.softLimit+spec.hardLimit).Minutes()+0.5))

	type waitResult struct {
		in  inbound
		err error
	}
	respCh := make(chan waitResult, 1)
	go func() {
		in, _, err := p.wait(key, ch, startAt, spec.softLimit+spec.hardLimit+time.Minute)
		t.ended.Store(true)
		respCh <- waitResult{in, err}
	}()
	soft := time.NewTimer(spec.softLimit)
	defer soft.Stop()
	var hard <-chan time.Time

loop:
	for {
		select {
		case r := <-respCh:
			t.resp, t.endErr = r.in, r.err
			break loop
		case n := <-p.notifyCh:
			t.onInbound(n)
		case req := <-p.permCh:
			t.onPermission(req)
		case <-soft.C:
			t.cancel(fmt.Sprintf("%s 内未结束", spec.softLimit))
		case <-hard:
			t.endErr = errTimeout
			break loop
		case <-ctx.Done():
			t.endErr = ctx.Err()
			break loop
		}
		if !t.cancelAt.IsZero() && hard == nil {
			hard = time.After(spec.hardLimit)
		}
	}
	t.finished = true
	respAt := t.resp.at
	if t.endErr == nil {
		// 响应之后再收集 3 秒，观察 Turn 结束后的更新。
		tail := time.NewTimer(3 * time.Second)
	collect:
		for {
			select {
			case n := <-p.notifyCh:
				t.onInbound(n)
			case req := <-p.permCh:
				t.onPermission(req)
			case <-tail.C:
				break collect
			}
		}
	} else {
		respAt = time.Now()
	}
	// Turn 结束时仍挂起的审批一律以 cancelled 回复，每个审批只回复一次。
	for _, req := range append([]inbound(nil), t.pending...) {
		t.answer(req, "", "Turn 结束时仍挂起")
	}
	for _, req := range drainPerms(p) {
		t.permSeen++
		t.pending = append(t.pending, req)
		t.answer(req, "", "Turn 结束后到达")
	}
	items := p.endCapture(c)
	tailFrom := len(items)
	for i, it := range items {
		if it.at.After(respAt) {
			tailFrom = i
			break
		}
	}
	ex.Inbound = raws(items)
	ex.TailFrom = &tailFrom
	ex.ElapsedMs = respAt.Sub(startAt).Milliseconds()
	switch {
	case errors.Is(t.endErr, errTimeout):
		ex.Outcome = "timeout"
	case t.endErr != nil:
		ex.Outcome = "exited"
		ex.Note = t.endErr.Error()
	case t.resp.msg.Error != nil:
		ex.Outcome = "rpc_error"
		ex.Error = t.resp.msg.Error
	default:
		ex.Outcome = "ok"
		ex.Result = t.resp.msg.Result
	}
	s.rec.add(ex)
	s.report(ex)
	if ex.Error != nil {
		s.checkStop(ex.Error)
	}
	res := asMap(decodeAny(ex.Result))
	t.outcome = ex.Outcome
	t.stopReason = asString(res["stopReason"])
	f := map[string]any{
		"outcome":            ex.Outcome,
		"elapsedMs":          ex.ElapsedMs,
		"promptNumber":       s.promptsSent,
		"resultKeys":         sortedKeys(res),
		"resultKeyPaths":     keyPathsOf(res),
		"stopReason":         res["stopReason"],
		"resultMeta":         res["_meta"],
		"firstUpdateType":    t.firstUpdateType,
		"firstAtMs":          t.firstAt,
		"lastAtMs":           t.lastAt,
		"chunkStats":         map[string]any{"agent_message_chunk": chunkStats(t.chunkTimes["agent_message_chunk"]), "agent_thought_chunk": chunkStats(t.chunkTimes["agent_thought_chunk"])},
		"counts":             t.counts,
		"permissionRequests": t.permSeen,
		"permissions":        t.perms,
		"toolCalls":          t.toolCalls,
		"toolSequences":      t.toolSeq,
		"replyChars":         len([]rune(t.reply.String())),
		"replySample":        truncate(t.reply.String(), 600),
		"thoughtChars":       len([]rune(t.thought.String())),
		"thoughtSample":      truncate(t.thought.String(), 200),
		"updates":            summarizeNotifications(raws(items[:tailFrom]), sess.ID),
		"updatesAfterResult": summarizeNotifications(raws(items[tailFrom:]), sess.ID),
		"notes":              t.notes,
	}
	if !t.firstUpdateAt.IsZero() {
		f["firstUpdateAfterMs"] = t.ms(t.firstUpdateAt)
	}
	if !t.cancelAt.IsZero() {
		f["cancel"] = map[string]any{
			"sentAfterMs":           t.ms(t.cancelAt),
			"reason":                t.cancelReason,
			"responseAfterCancelMs": respAt.Sub(t.cancelAt).Milliseconds(),
			"updatesAfterCancel":    t.afterCancel,
		}
	}
	if ex.Error != nil {
		f["error"] = ex.Error
	}
	var wins []map[string]any
	for _, w := range t.windows {
		wins = append(wins, map[string]any{
			"name": w.name, "fromMs": t.ms(w.from), "toMs": t.ms(w.to),
			"inbound": summarizeNotifications(raws(itemsBetween(items, w.from, w.to)), sess.ID),
		})
	}
	f["windows"] = wins
	s.rec.find("turn."+spec.name, f)
	say("%s：prompt（%s）结束，outcome=%s stopReason=%s，耗时 %d ms，审批 %d 个", p.name, spec.name, ex.Outcome, t.stopReason, ex.ElapsedMs, t.permSeen)
	return t
}

// chunkBurstGapMs 是把片段分成连续输出段的间隔：相邻片段相隔超过它就算新的一段（例如工具调用前后各一段）。
const chunkBurstGapMs = 1000

// chunkStats 汇总一类片段的到达时间（相对写出 prompt，毫秒，按到达顺序）：数量、首末时间与跨度、相邻间隔的
// 分位数，以及按 chunkBurstGapMs 切分的连续输出段。供进度事件合并的取舍参考。
func chunkStats(times []int64) map[string]any {
	out := map[string]any{"count": len(times)}
	if len(times) == 0 {
		return out
	}
	first, last := times[0], times[len(times)-1]
	out["firstMs"], out["lastMs"], out["spanMs"] = first, last, last-first
	if len(times) < 2 {
		return out
	}
	gaps := make([]int64, 0, len(times)-1)
	for i := 1; i < len(times); i++ {
		gaps = append(gaps, times[i]-times[i-1])
	}
	sorted := append([]int64(nil), gaps...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	pick := func(q float64) int64 { return sorted[int(q*float64(len(sorted)-1)+0.5)] }
	out["gapMs"] = map[string]int64{"min": sorted[0], "p50": pick(0.5), "p90": pick(0.9), "max": sorted[len(sorted)-1]}
	var bursts []map[string]int64
	start, n := times[0], int64(1)
	for i := 1; i <= len(times); i++ {
		if i == len(times) || times[i]-times[i-1] > chunkBurstGapMs {
			end := times[i-1]
			if len(bursts) < 20 {
				bursts = append(bursts, map[string]int64{"count": n, "fromMs": start, "toMs": end, "spanMs": end - start})
			}
			if i < len(times) {
				start, n = times[i], 1
			}
			continue
		}
		n++
	}
	out["bursts"] = bursts
	return out
}

func itemsBetween(items []inbound, from, to time.Time) []inbound {
	var out []inbound
	for _, it := range items {
		if !it.at.Before(from) && !it.at.After(to) {
			out = append(out, it)
		}
	}
	return out
}

// replyPermission 写出对入站审批的回复并记录。
func (s *scenario) replyPermission(p *proc, step string, req inbound, result map[string]any) *exchange {
	err := p.reply(req.msg.ID, result, nil)
	ex := &exchange{
		Step:      step,
		Proc:      p.name,
		Kind:      "reply",
		Method:    "session/request_permission",
		Params:    req.msg.Params,
		Result:    mustJSON(result),
		Outcome:   "ok",
		StartMs:   s.rec.sinceMs(req.at),
		ElapsedMs: time.Since(req.at).Milliseconds(),
		Inbound:   []json.RawMessage{req.raw},
	}
	if err != nil {
		ex.Outcome = "write_failed"
		ex.Note = err.Error()
	}
	s.rec.add(ex)
	s.report(ex)
	return ex
}

// promptPhase 依次执行 -prompts 选定的 prompt 场景，并在前后记录 session/list 与历史。
func (s *scenario) promptPhase(ctx context.Context, p1 *proc, a *sessionInfo) error {
	if s.cfg.noPrompt {
		s.skip("p1.session_prompt", "session/prompt", "使用了 -no-prompt")
		return nil
	}
	var p2 *proc
	if s.cfg.prompts["approval"] || s.cfg.prompts["cancel"] {
		// 第二个进程：Turn 进行中（审批待处理；第一个 prompt 没有审批时改在输出期间）加载会话 A。
		p2 = s.startInit(ctx, "p2")
	}
	_, _ = s.snapshot(p1, "p1.session_list_before_prompts")
	var t1, t2 *turnState
	if s.cfg.prompts["approval"] {
		t1 = s.turnApproval(ctx, p1, p2, a)
		if err := s.stopErr(); err != nil {
			return err
		}
		_, _ = s.snapshot(p1, "p1.session_list_after_turn_approval")
		s.rec.find("history.afterTurnApproval", s.historyOnce(p1, "p1.session_history_after_turn_approval", a.ID, 100, "kiro_session_history_with_turns"))
	}
	if s.cfg.prompts["cancel"] {
		var p3 *proc
		if s.leaseTurnDone || !s.alive(p2) {
			// 第三个进程：在 Turn 输出期间加载会话 A，观察是否收到实时更新。
			p3 = s.startInit(ctx, "p3")
		}
		t2 = s.turnCancel(ctx, p1, p2, p3, a, t1)
		if err := s.stopErr(); err != nil {
			return err
		}
		_, _ = s.snapshot(p1, "p1.session_list_after_turn_cancel")
		s.rec.find("history.afterTurnCancel", s.historyOnce(p1, "p1.session_history_after_turn_cancel", a.ID, 100, "kiro_session_history_with_turns"))
	}
	if s.alive(p2) {
		s.shutdownProc(p2)
	}
	if s.cfg.prompts["image"] {
		switch {
		case !s.imageAdv:
			s.skip("p1.session_prompt_image", "session/prompt", "Initialize_Result 没有公布 promptCapabilities.image")
		case (t1 != nil && !t1.ok()) || (t2 != nil && !t2.ok()):
			s.skip("p1.session_prompt_image", "session/prompt", "前面的 prompt 没有正常结束，不发送图片 prompt")
		default:
			s.turnImage(ctx, p1, a)
			if err := s.stopErr(); err != nil {
				return err
			}
			_, _ = s.snapshot(p1, "p1.session_list_after_turn_image")
		}
	}
	var tr *turnState
	if s.cfg.prompts["reply"] {
		tr = s.turnReply(ctx, p1, a)
		if err := s.stopErr(); err != nil {
			return err
		}
		_, _ = s.snapshot(p1, "p1.session_list_after_turn_reply")
	}
	if s.cfg.prompts["conflict"] {
		if s.promptsSent == 0 || (tr != nil && !tr.ok()) {
			s.skip("p6.session_prompt_held", "session/prompt", "会话 A 还没有在 p1 中完成过 Turn，p1 不持有会话，冲突测试没有意义")
		} else {
			s.conflictTest(ctx, p1, a)
			if err := s.stopErr(); err != nil {
				return err
			}
		}
	}
	return nil
}

// turnReply 是不用工具的最小 prompt：为带 beforeMessageId 游标的历史读取与冲突测试准备一个完成的 Turn。
func (s *scenario) turnReply(ctx context.Context, p1 *proc, a *sessionInfo) *turnState {
	spec := &turnSpec{
		name: "reply", step: "p1.session_prompt_reply", fixture: "session_prompt_reply",
		prompt:    []any{textBlock(promptReplyText)},
		softLimit: 2 * time.Minute, hardLimit: 2 * time.Minute,
	}
	spec.onPermission = func(t *turnState, req inbound) { t.answer(req, "reject_once", "这个 prompt 不需要工具") }
	return s.runTurn(ctx, p1, a, spec)
}

// conflictTest 在会话 A 刚由 p1 完成 Turn（p1 持有会话）时，让全新的 p6 加载 A、重命名 A，再对 A 发
// prompt。按内置引擎源码，prompt 需要会话的写入租约，被其他进程持有时以 SessionHeldElsewhereError
// 拒绝且不调用模型；万一被接受，收到首条输出就发送 session/cancel。最后关闭会话、结束 p6，并从 p1
// 确认会话仍可读写（只读 session/list 与历史，不再发 prompt）。
func (s *scenario) conflictTest(ctx context.Context, p1 *proc, a *sessionInfo) {
	const fx = "session_prompt_held_elsewhere"
	r := map[string]any{}
	defer s.rec.find("conflict", r)
	p6 := s.startInit(ctx, "p6")
	if p6 == nil {
		r["error"] = "p6 未能启动或初始化"
		return
	}
	defer s.shutdownProc(p6)
	r["listBefore"], _ = s.snapshot(p6, "p6.session_list_held")
	load := s.loadWith(p6, "p6.session_load_held", a, 45*time.Second, 3*time.Second, fx)
	r["load"] = loadSummary(load, a.ID)
	if load.ex.Outcome != "ok" {
		return
	}
	r["renameHeld"] = s.rename(p6, "p6.session_rename_held", a.ID, renameTitleHeld)
	spec := &turnSpec{
		name: "conflict", step: "p6.session_prompt_held", fixture: fx,
		prompt:    []any{textBlock(promptReplyText)},
		softLimit: time.Minute, hardLimit: time.Minute,
	}
	spec.onUpdate = func(t *turnState, kind string) {
		if kind == "agent_message_chunk" || kind == "agent_thought_chunk" {
			t.cancel("持有方之外的进程居然开始了 Turn，立即中断")
		}
	}
	spec.onPermission = func(t *turnState, req inbound) { t.cancel("持有方之外的进程收到了审批，立即中断") }
	t := s.runTurn(ctx, p6, a, spec)
	r["prompt"] = map[string]any{"outcome": t.outcome, "stopReason": t.stopReason, "counts": t.counts, "cancelSent": !t.cancelAt.IsZero()}
	if t.outcome == "ok" {
		say("注意：p6 在会话被 p1 持有时成功发出了 prompt")
	}
	cl := s.closeSession(p6, "p6.session_close_held", a.ID)
	cl.ex.Fixture = fx
	r["close"] = callSummary(cl)
	r["listP1After"], _ = s.snapshot(p1, "p1.session_list_after_conflict")
	r["p1HistoryAfter"] = s.historyOnce(p1, "p1.session_history_after_conflict", a.ID, 100, s.historyFixture())
}

// turnApproval 是第一个 prompt：autopilot 为 off 时让 agent 在一次性项目目录写一个小文件。
// 第一个审批待处理期间，第二个进程加载同一会话、关闭并退出；之后以一次性允许回复。
func (s *scenario) turnApproval(ctx context.Context, p1, p2 *proc, a *sessionInfo) *turnState {
	spec := &turnSpec{
		name: "approval", step: "p1.session_prompt_approval", fixture: "session_prompt_end_turn",
		prompt:    []any{textBlock(promptApprovalText)},
		softLimit: 4 * time.Minute, hardLimit: 2 * time.Minute,
		notes: map[string]any{"autopilot": currentOf(a, "autopilot")},
	}
	allowed := false
	steered := false
	spec.onPermission = func(t *turnState, req inbound) {
		if t.permSeen == 1 && s.alive(p2) && !s.leaseTurnDone {
			t.notes["leaseDuringApproval"] = s.leaseDuringTurn(t, p2, "approval_pending")
		}
		// 第一个审批待处理时，持有会话的 p1 调用一次 _session/steer（整个探针只调用这一次）。
		if t.permSeen == 1 && !steered && !t.ended.Load() {
			steered = true
			t.notes["steerDuringApproval"] = s.steerDuringTurn(t, "approval_pending")
		}
		switch {
		case t.ended.Load():
			t.answer(req, "", "第二个进程测试期间 Turn 已结束")
		case t.permSeen > 4:
			t.answer(req, "reject_once", "审批请求过多")
			t.cancel("审批请求超过 4 个")
		case allowed:
			t.answer(req, "reject_once", "探针只批准一个审批")
		default:
			// 只一次性允许探针要求的那条无害命令，其余一律一次性拒绝。
			ok, why := t.harmless(req)
			if ok {
				allowed = true
				t.answer(req, "allow_once", why)
			} else {
				t.answer(req, "reject_once", why)
			}
		}
	}
	return s.runTurn(ctx, p1, a, spec)
}

// turnCancel 是第二个 prompt：要求输出长文本，收到首个 agent_message_chunk 后发送 session/cancel。
// 第一个 prompt 没有出现审批时，先让第二个进程在输出期间加载会话；否则（第一个 prompt 正常结束时）
// 让第三个进程在输出期间加载会话，观察它是否收到实时更新。
func (s *scenario) turnCancel(ctx context.Context, p1, p2, p3 *proc, a *sessionInfo, t1 *turnState) *turnState {
	observe := s.alive(p3) && (t1 == nil || t1.ok())
	spec := &turnSpec{
		name: "cancel", step: "p1.session_prompt_cancel", fixture: "session_prompt_cancelled",
		prompt:    []any{textBlock(promptCancelText)},
		softLimit: 90 * time.Second, hardLimit: 2 * time.Minute,
	}
	triggered := false
	spec.onUpdate = func(t *turnState, kind string) {
		if kind != "agent_message_chunk" || triggered || !t.cancelAt.IsZero() {
			return
		}
		triggered = true
		switch {
		case !s.leaseTurnDone && s.alive(p2):
			t.notes["leaseDuringStreaming"] = s.leaseDuringTurn(t, p2, "streaming")
		case observe:
			t.notes["observeDuringStreaming"] = s.observeDuringStreaming(t, p3)
		}
		if t.ended.Load() {
			t.notes["endedBeforeCancel"] = true
			return
		}
		t.cancel("收到首个 agent_message_chunk")
	}
	spec.onPermission = func(t *turnState, req inbound) {
		// 这个 prompt 不需要工具：出现审批就立即中断；cancel 先以 cancelled 回复全部待处理审批。
		t.cancel("输出前出现了审批请求")
	}
	return s.runTurn(ctx, p1, a, spec)
}

// turnImage 是第三个 prompt：附带探针生成的 8x8 纯红 PNG，问图片的颜色。
func (s *scenario) turnImage(ctx context.Context, p1 *proc, a *sessionInfo) *turnState {
	data, err := solidPNG(color.RGBA{R: 255, A: 255})
	if err != nil {
		s.skip("p1.session_prompt_image", "session/prompt", "无法生成 PNG："+err.Error())
		return nil
	}
	spec := &turnSpec{
		name: "image", step: "p1.session_prompt_image", fixture: "session_prompt_image",
		prompt: []any{
			textBlock(promptImageText),
			map[string]any{"type": "image", "mimeType": "image/png", "data": data},
		},
		softLimit: 3 * time.Minute, hardLimit: 2 * time.Minute,
		notes: map[string]any{"image": map[string]any{"width": 8, "height": 8, "color": "纯红 (255,0,0)", "mimeType": "image/png", "base64Len": len(data)}},
	}
	spec.onPermission = func(t *turnState, req inbound) { t.answer(req, "reject_once", "图片 prompt 不需要工具") }
	return s.runTurn(ctx, p1, a, spec)
}

// solidPNG 生成 8x8 的纯色 PNG 并返回 base64（不读取任何本地文件）。
func solidPNG(c color.RGBA) (string, error) {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

// leaseDuringTurn 在 Turn 进行中让另一个进程加载同一会话：先从两个进程各读一次 session/list，
// 另一个进程在未加载时读历史，再加载、观察 5 秒、读历史、session/close 并退出，最后从本进程再读一次
// session/list。另一个进程收到的入站审批只记录，不回复。
func (s *scenario) leaseDuringTurn(t *turnState, p2 *proc, phase string) map[string]any {
	s.leaseTurnDone = true
	a := t.sess
	from := time.Now()
	r := map[string]any{"phase": phase, "pendingApprovals": len(t.pending), "turnEndedBefore": t.ended.Load()}
	say("%s：Turn 进行中（%s），%s 开始加载同一会话", t.p.name, phase, p2.name)
	r["listP1Before"], _ = s.snapshot(t.p, t.p.name+".session_list_"+phase)
	r["listP2Before"], _ = s.snapshot(p2, p2.name+".session_list_"+phase)
	r["historyUnloaded"] = s.historyOnce(p2, p2.name+".session_history_unloaded_"+phase, a.ID, 100, "kiro_session_history_unloaded")
	load := s.loadWith(p2, p2.name+".session_load_"+phase, a, 45*time.Second, 3*time.Second, "session_load_during_turn")
	r["load"] = loadSummary(load, a.ID)
	switch load.ex.Outcome {
	case "ok":
		r["replaySequence"] = s.replaySequence(load.items[:load.tailFrom], a.ID)
		say("注意：%s 在 Turn 进行中成功加载了同一会话", p2.name)
	case "rpc_error":
		// 之后重新加载遇到同样的错误时，按占用冲突重试。
		if s.leaseErr == nil {
			s.leaseErr = load.ex.Error
		}
	}
	// 加载之后观察 5 秒：另一个进程是否收到该会话的实时更新或审批请求。
	c2 := p2.beginCapture()
	time.Sleep(5 * time.Second)
	live := p2.endCapture(c2)
	r["observeAfterLoad"] = summarizeNotifications(raws(live), a.ID)
	if len(live) > 0 {
		s.rec.add(&exchange{Step: p2.name + ".observe_after_load_" + phase, Proc: p2.name, Kind: "background", Fixture: "session_load_during_turn", Outcome: "info", Inbound: raws(live), Note: "加载之后 5 秒内收到的消息"})
	}
	perms := drainPerms(p2)
	r["permissionRequestsInSecond"] = len(perms)
	if len(perms) > 0 {
		s.rec.add(&exchange{Step: p2.name + ".permission_requests_" + phase, Proc: p2.name, Kind: "background", Fixture: "session_load_during_turn", Outcome: "info", Inbound: raws(perms), Note: "另一个进程收到的入站审批（未回复）"})
	}
	if load.ex.Outcome == "ok" {
		// 不持有会话的进程调用需要写入租约的方法：预期以 SessionHeldElsewhereError 拒绝，不影响 p1 的 Turn。
		probe := s.leaseProbe(p2, p2.name+".session_steer_clear_"+phase, a.ID)
		r["steerClearInSecond"] = probe
		r["writeTakeover"] = probe["outcome"] == "ok"
		if probe["outcome"] == "ok" {
			say("警告：%s 在 Turn 进行中取得了会话的写入租约（第二个进程直接接管了会话）", p2.name)
		}
	}
	r["historyAfterLoad"] = s.historyOnce(p2, p2.name+".session_history_"+phase, a.ID, 100, "kiro_session_history_with_turns")
	cl := s.closeSession(p2, p2.name+".session_close_"+phase, a.ID)
	r["close"] = callSummary(cl)
	r["exit"] = s.shutdownProc(p2)
	r["listP1AfterExit"], _ = s.snapshot(t.p, t.p.name+".session_list_after_"+p2.name+"_exit_"+phase)
	r["turnEndedDuring"] = t.ended.Load()
	t.windows = append(t.windows, turnWindow{name: phase, from: from, to: time.Now()})
	s.rec.find("leaseDuringTurn."+phase, r)
	return r
}

// observeDuringStreaming 在 Turn 正在输出时让另一个进程加载同一会话，观察 3 秒内是否收到
// 该 Turn 的实时更新，然后关闭会话（进程留给之后的空闲占用测试）。
func (s *scenario) observeDuringStreaming(t *turnState, p3 *proc) map[string]any {
	a := t.sess
	from := time.Now()
	r := map[string]any{"turnEndedBefore": t.ended.Load()}
	say("%s：Turn 正在输出，%s 开始加载同一会话", t.p.name, p3.name)
	r["listBefore"], _ = s.snapshot(p3, p3.name+".session_list_streaming")
	load := s.loadWith(p3, p3.name+".session_load_streaming", a, 30*time.Second, 0, "session_load_during_turn")
	r["load"] = loadSummary(load, a.ID)
	if load.ex.Outcome == "ok" {
		r["replaySequence"] = s.replaySequence(load.items, a.ID)
	}
	c3 := p3.beginCapture()
	time.Sleep(3 * time.Second)
	live := p3.endCapture(c3)
	r["observeAfterLoad"] = summarizeNotifications(raws(live), a.ID)
	if len(live) > 0 {
		s.rec.add(&exchange{Step: p3.name + ".observe_after_load_streaming", Proc: p3.name, Kind: "background", Fixture: "session_load_during_turn", Outcome: "info", Inbound: raws(live), Note: "加载之后 3 秒内收到的消息"})
	}
	perms := drainPerms(p3)
	r["permissionRequestsInSecond"] = len(perms)
	if len(perms) > 0 {
		s.rec.add(&exchange{Step: p3.name + ".permission_requests_streaming", Proc: p3.name, Kind: "background", Fixture: "session_load_during_turn", Outcome: "info", Inbound: raws(perms), Note: "另一个进程收到的入站审批（未回复）"})
	}
	if load.ex.Outcome == "ok" {
		r["close"] = callSummary(s.closeSession(p3, p3.name+".session_close_streaming", a.ID))
	}
	r["turnEndedDuring"] = t.ended.Load()
	t.windows = append(t.windows, turnWindow{name: "streaming_observe", from: from, to: time.Now()})
	s.rec.find("observeDuringStreaming", r)
	return r
}
