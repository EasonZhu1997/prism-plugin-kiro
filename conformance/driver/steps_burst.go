package main

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// progressWindow 是插件合并回复进度事件的窗口（设计决定 D15）：同一会话每个窗口至多推送一条回复进度事件。场景中带 tagBurst
// 的 prompt 规则连续发出 300 个、没有间隔的单字符回复片段（testdata/conformance.json）。
const progressWindow = 200 * time.Millisecond

// replyProgress 报告 Plugin_Event 是否是回复片段的进度事件：session.updated，不带工具步骤（插件的 payload.tool，桩插件的
// tool_call_id）、detail_snapshot 与 session_hint。
func (e event) replyProgress() bool {
	if e.Name != eventPlugin || e.pluginType() != eventTypeUpdated {
		return false
	}
	p := e.payload()
	for _, k := range []string{"tool", "tool_call_id", "detail_snapshot", "session_hint"} {
		if _, ok := p[k]; ok {
			return false
		}
	}
	return true
}

// hubText 返回 Hub 0.1.24 从 Plugin_Event 取出的助手消息文本：payload 的 text、delta、message、content、item 中第一个非空的
// 字符串，都没有时取 summary（internal/bridge/router.go 的 assistantTextFromEvent）。
func (e event) hubText() string {
	p := e.payload()
	for _, k := range []string{"text", "delta", "message", "content", "item"} {
		if s := strings.TrimSpace(str(p[k])); s != "" {
			return s
		}
	}
	return strings.TrimSpace(str(e.Event["summary"]))
}

// ruleChunks 返回带 tag 的 prompt 规则中 Fake 发出的回复片段数：各 message 步骤按字符平均拆成 chunks 段，段数不超过字符数。
func (d *driver) ruleChunks(tag string) int {
	for _, r := range d.sc.Prompt.Rules {
		if r.TextContains != tag {
			continue
		}
		n := 0
		for _, st := range r.Turn.Steps {
			if st.Type == fakeacp.StepMessage {
				n += min(max(st.Chunks, 1), max(utf8.RuneCountInString(st.Text), 1))
			}
		}
		return n
	}
	panic("场景中没有标签 " + tag)
}

// 覆盖：需求 13.1、13.10、14.3 与设计决定 D15（会话 A 的一轮突发回复：Fake 连续发出 300 个回复片段，片段之间没有间隔。订阅
// 收到的回复进度事件少于片段数，且不超过 2 + 耗时/200 毫秒条——静默之后的第一条、每个窗口结束时至多一条、终态之前推出的
// 一条；这些事件的文本只增不减，终态之前的最后一条是完整回复，终态的 summary 同样是完整回复，终态之后没有该 Turn 的回复进度；
// Turn 结束后关闭会话）。
func (d *driver) stepBurst(c *checker) error {
	m := d.recMark()
	evMark := d.plugin.mark()
	reply, chunks := d.ruleReply(tagBurst), d.ruleChunks(tagBurst)
	start := time.Now()
	runID := d.send(c, d.sessA, "conformance-msg-a-burst", tagBurst+" 请连续输出很多片段")
	if runID == "" {
		return errStop
	}
	term, err := d.waitRun(d.sessA, runID, 60*time.Second)
	if err != nil {
		return err
	}
	d.checkTerminal(c, term, "run.completed", "completed", runID, d.sidA)
	c.check(strings.TrimSpace(str(term["summary"])) == reply, "run.completed 的 summary 应为完整回复（%d 个字符，需求 14.3），实际为 %q",
		utf8.RuneCountInString(reply), clip(str(term["summary"]), 80))
	_, ok := d.waitSubEvent(evMark, d.subA, 5*time.Second, func(e event) bool {
		return terminalTypes[e.pluginType()] && e.runID() == runID
	})
	if !c.check(ok, "订阅应收到该 Turn 的终态事件（需求 13.10）") {
		return errStop
	}
	// 该 Turn 的回复进度都在 send 之后、订阅收到终态之前推送：耗时取到这里为止。
	elapsed := time.Since(start)

	var texts []string
	ended := false
	for _, e := range d.subEvents(evMark, d.subA) {
		if e.runID() != runID {
			continue
		}
		switch {
		case terminalTypes[e.pluginType()]:
			ended = true
		case e.replyProgress():
			c.check(!ended, "终态之后不应再推送该 Turn 的回复进度事件（设计决定 D15）")
			texts = append(texts, e.hubText())
		}
	}
	limit := 2 + int(elapsed/progressWindow)
	c.check(len(texts) > 0, "Turn 结束之前订阅应收到回复进度事件（需求 13.1）")
	c.check(len(texts) < chunks && len(texts) <= limit,
		"%d 个回复片段的突发应合并推送（设计决定 D15：同一会话每 200 毫秒至多一条）：回复进度事件应少于片段数，且不超过 2 + 耗时 %.2f 秒/200 毫秒 = %d 条，实际 %d 条",
		chunks, elapsed.Seconds(), limit, len(texts))
	prev := ""
	for _, t := range texts {
		if !c.check(strings.HasPrefix(t, prev) && strings.HasPrefix(reply, t), "回复进度事件的文本应只增不减且是完整回复的前缀：%q 之后为 %q",
			clip(prev, 40), clip(t, 40)) {
			break
		}
		prev = t
	}
	if len(texts) > 0 {
		last := texts[len(texts)-1]
		c.check(last == reply, "终态之前的最后一条回复进度事件应带完整回复（%d 个字符），实际为 %d 个字符",
			utf8.RuneCountInString(reply), utf8.RuneCountInString(last))
	}
	d.expectReleased(c, d.sidA, m, "突发回复的 Turn 结束后")
	return nil
}
