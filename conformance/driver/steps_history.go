package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// readHistory 建立历史流并等到初始读取结束（Live 为 false 时为 end，为 true 时为 page_end），返回该流的事件。
func (d *driver) readHistory(session obj, streamID string, limit int, live bool) ([]event, error) {
	evMark := d.plugin.mark()
	res, err := d.callObj("adapter.readHistoryStream", obj{
		"session": session, "request": obj{"stream_id": streamID, "limit": limit, "live": live},
	})
	if err != nil {
		return nil, err
	}
	if got := str(res["stream_id"]); got != streamID {
		return nil, fmt.Errorf("readHistoryStream 应回显 stream_id %q，实际为 %q", streamID, got)
	}
	_, ok := d.plugin.waitEvent(evMark, d.budget(30*time.Second), func(e event) bool {
		if e.Name != eventHistory || str(e.Body["stream_id"]) != streamID {
			return false
		}
		t := str(e.Body["type"])
		return t == "end" || t == "error" || (live && t == "page_end")
	})
	if !ok {
		return nil, fmt.Errorf("历史流 %s 在 30 秒内没有结束初始读取（没有收到 end 或 error）", streamID)
	}
	var out []event
	for _, e := range d.plugin.eventsSince(evMark) {
		if e.Name == eventHistory && str(e.Body["stream_id"]) == streamID {
			out = append(out, e)
		}
	}
	return out, nil
}

// turnEvents 返回历史流中的 turn 事件；最后一个事件不是 end 时记入 c。
func turnEvents(c *checker, events []event, streamID string) []obj {
	if len(events) > 0 {
		last := events[len(events)-1].Body
		c.check(str(last["type"]) == "end", "历史流 %s 应以 end 结束（需求 17.2），实际最后一个事件为 %s：%s", streamID, str(last["type"]), str(last["error"]))
	}
	var turns []obj
	for _, e := range events {
		if str(e.Body["type"]) != "turn" {
			continue
		}
		c.check(str(e.Body["source"]) == "initial" && str(e.Body["operation"]) == "append",
			"初始读取的 turn 事件 source 应为 initial、operation 应为 append（需求 17.1），实际为 %s/%s", str(e.Body["source"]), str(e.Body["operation"]))
		turn := asObj(e.Body["turn"])
		c.check(fmt.Sprint(turn["revision"]) == "1", "初始读取的 turn 事件 revision 应为 1（需求 17.1），实际为 %v", turn["revision"])
		turns = append(turns, turn)
	}
	return turns
}

// 覆盖：需求 17.1、17.2、17.3、17.4、17.6、17.10、11.7、9.3、9.7（最近 N 个 Turn 从新到旧推送；Limit 小于 1 时
// N 为 20；以 replayLimit 加载后用非空游标向前翻页；Turn 的组织、工具步骤与图片元数据；ID 稳定；读完关闭会话）。
func (d *driver) stepHistory(c *checker) error {
	spec := d.spec(sessHistory)
	turns := spec.Turns
	n := min(20, len(turns))
	m := d.recMark()
	rawSince := d.plugin.rawMark()
	events, err := d.readHistory(d.nativeOf(sessHistory), "conformance-history-1", 0, false)
	if err != nil {
		return err
	}
	got := turnEvents(c, events, "conformance-history-1")
	if !c.check(len(got) == n, "Limit 为 0 时应推送最近的 %d 个 Turn（需求 17.1；场景共 %d 个，最早的若干个需要以 _kiro/session/history 向前翻页才能读到），实际 %d 个",
		n, len(turns), len(got)) {
		return errStop
	}
	seen := map[string]bool{}
	d.historyIDs = nil
	for i, turn := range got {
		index := len(turns) - i // 场景中的第几轮（从 1 开始）
		d.checkHistoryTurn(c, turn, turns[index-1], index)
		id, key := str(turn["turn_id"]), str(turn["order_key"])
		c.check(id != "" && key != "", "历史第 %d 轮应有 turn_id 与 order_key", index)
		c.check(!seen[id], "turn_id %q 重复", id)
		seen[id] = true
		d.historyIDs = append(d.historyIDs, [2]string{id, key})
	}
	for _, img := range spec.Turns[len(turns)-1].User.Images {
		for _, line := range d.plugin.rawSince(rawSince) {
			if img.Data != "" && strings.Contains(line, img.Data) {
				c.fail("插件输出给 Hub 的帧中不应含图片的 base64 数据（需求 11.7）")
				break
			}
		}
	}
	log, err := d.records()
	if err != nil {
		return err
	}
	loads := requestsSince(log, m, "session/load", sessHistory)
	c.check(len(loads) >= 1, "读取未打开的会话应先以 replayLimit 调用 session/load（需求 17.10），实际 %d 次", len(loads))
	for _, r := range requestsSince(log, m, "_kiro/session/history", sessHistory) {
		c.check(str(params(r)["beforeMessageId"]) != "", "_kiro/session/history 必须带非空 beforeMessageId（需求 17.10）：%s", string(r.Params))
	}
	d.expectReleased(c, sessHistory, m, "readHistoryStream 读完之后")

	m = d.recMark()
	events, err = d.readHistory(d.nativeOf(sessHistory), "conformance-history-2", 2, false)
	if err != nil {
		return err
	}
	second := turnEvents(c, events, "conformance-history-2")
	if c.check(len(second) == 2, "Limit 为 2 时应只推送最近的 2 个 Turn（需求 17.1），实际 %d 个", len(second)) && len(d.historyIDs) >= 2 {
		for i, turn := range second {
			c.check(str(turn["turn_id"]) == d.historyIDs[i][0] && str(turn["order_key"]) == d.historyIDs[i][1],
				"同一 Turn 在多次读取中的 turn_id 与 order_key 应相同（需求 17.4）：第一次 %v，第二次 [%s %s]", d.historyIDs[i], str(turn["turn_id"]), str(turn["order_key"]))
		}
	}
	d.expectReleased(c, sessHistory, m, "第二次 readHistoryStream 读完之后")
	return nil
}

// checkHistoryTurn 核对历史流中的一个 Turn 与场景中的第 index 轮（需求 17.3、17.6、11.7）。
func (d *driver) checkHistoryTurn(c *checker, turn obj, spec fakeacp.TurnSpec, index int) {
	label := fmt.Sprintf("历史第 %d 轮", index)
	var users, assistants []obj
	for _, item := range asList(turn["messages"]) {
		msg := asObj(item)
		switch strings.ToLower(str(msg["role"])) {
		case "user":
			users = append(users, msg)
		case "assistant":
			assistants = append(assistants, msg)
		}
	}
	if !c.check(len(users) == 1 && len(assistants) >= 1, "%s 应由一条用户消息及其后的助手消息组成（需求 17.3），实际用户 %d 条、助手 %d 条", label, len(users), len(assistants)) {
		return
	}
	user := users[0]
	c.check(strings.Contains(str(user["content"]), spec.User.Text), "%s 的用户消息应含 %q，实际为 %q", label, spec.User.Text, clip(str(user["content"]), 120))
	var text strings.Builder
	var steps []obj
	for _, a := range assistants {
		text.WriteString(str(a["content"]))
		for _, s := range asList(asObj(a["progress"])["steps"]) {
			if st := asObj(s); strings.ToLower(str(st["kind"])) == "tool" {
				steps = append(steps, st)
			}
		}
	}
	reply := turnReply(spec)
	c.check(strings.Contains(text.String(), reply), "%s 的助手消息应含回复 %q，实际为 %q", label, reply, clip(text.String(), 120))
	c.check(!strings.Contains(text.String(), thoughtMarker) && !strings.Contains(str(user["content"]), thoughtMarker),
		"%s 不应包含 agent_thought_chunk 的内容（需求 17.6）", label)
	var tools []fakeacp.Step
	for _, st := range spec.Steps {
		if st.Type == fakeacp.StepTool {
			tools = append(tools, st)
		}
	}
	if c.check(len(steps) == len(tools), "%s 的助手消息 Progress 中应有 %d 个 Kind 为 tool 的步骤（需求 17.3），实际 %d 个", label, len(tools), len(steps)) {
		for j, st := range steps {
			want := "completed"
			if tools[j].Fail {
				want = "failed"
			}
			c.check(str(st["title"]) == tools[j].Title, "%s 第 %d 个工具步骤的标题应为 %q，实际为 %q", label, j+1, tools[j].Title, str(st["title"]))
			c.check(str(st["call_id"]) != "", "%s 第 %d 个工具步骤应以 toolCallId 作 CallID", label, j+1)
			c.check(str(st["status"]) == want, "%s 第 %d 个工具步骤的状态应为 %s，实际为 %q", label, j+1, want, str(st["status"]))
		}
	}
	var images []obj
	for _, a := range asList(asObj(user["metadata"])["attachments"]) {
		if att := asObj(a); str(att["kind"]) == "image" {
			images = append(images, att)
		}
	}
	if !c.check(len(images) == len(spec.User.Images), "%s 的用户消息 metadata.attachments 中应有 %d 个 kind 为 image 的附件（需求 11.7），实际 %d 个",
		label, len(spec.User.Images), len(images)) {
		return
	}
	for j, att := range images {
		c.check(str(att["name"]) != "" && str(att["mime_type"]) == spec.User.Images[j].MimeType,
			"%s 的图片附件应带 name 与 mime_type %s，实际为 %s", label, spec.User.Images[j].MimeType, jsonText(att))
		for k := range att {
			c.check(k == "name" || k == "mime_type" || k == "kind", "%s 的图片附件只应含 name、mime_type 与 kind（需求 11.7），实际含 %q", label, k)
		}
	}
}
