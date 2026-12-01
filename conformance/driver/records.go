package main

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// 本文件读取 fake-kiro-cli 写在记录目录中的 JSONL 记录（fakeacp.ReadLogDir），确认插件对 Kiro 一侧的调用：
// 调用了哪些 ACP 方法、参数是什么，以及会话何时打开、何时以 session/close 关闭。

// recMark 是记录的位置：每个 fake 进程已有记录的最大序号。之后的记录即 mark 之后发生的调用。
type recMark map[string]int64

func markOf(log *fakeacp.Log) recMark {
	m := recMark{}
	for _, r := range log.Records {
		if r.Seq > m[r.Proc] {
			m[r.Proc] = r.Seq
		}
	}
	return m
}

// recordsSince 返回 mark 之后的记录。
func recordsSince(log *fakeacp.Log, m recMark) []fakeacp.Record {
	var out []fakeacp.Record
	for _, r := range log.Records {
		if r.Seq > m[r.Proc] {
			out = append(out, r)
		}
	}
	return out
}

// requestsSince 返回 mark 之后收到的某方法的请求；sid 非空时只返回 params.sessionId 等于它的请求。
func requestsSince(log *fakeacp.Log, m recMark, method, sid string) []fakeacp.Record {
	var out []fakeacp.Record
	for _, r := range recordsSince(log, m) {
		if r.Kind == fakeacp.KindRequest && r.Method == method && (sid == "" || r.SessionID == sid) {
			out = append(out, r)
		}
	}
	return out
}

// opensSince 返回 mark 之后会话 sid 的打开记录（session/new 或 session/load 成功）；sid 为空时返回全部会话的。
func opensSince(log *fakeacp.Log, m recMark, sid string) []fakeacp.Record {
	var out []fakeacp.Record
	for _, r := range recordsSince(log, m) {
		if r.Kind == fakeacp.KindOpen && (sid == "" || r.SessionID == sid) {
			out = append(out, r)
		}
	}
	return out
}

// openNow 报告会话 sid 此刻是否在某个 fake 进程中打开着。
func openNow(log *fakeacp.Log, sid string) bool {
	for _, s := range log.Spans(sid) {
		if !s.Closed {
			return true
		}
	}
	return false
}

// closedOtherwise 返回 mark 之后打开、但不是以 session/close 关闭的次数（例如被删除或随进程退出）。
func closedOtherwise(log *fakeacp.Log, m recMark, sid string) int {
	n := 0
	for _, s := range log.Spans(sid) {
		if s.Open.Seq > m[s.Proc] && s.Closed && s.Close.Method != "session/close" {
			n++
		}
	}
	return n
}

// params 把记录的 params 解析为对象。
func params(r fakeacp.Record) obj {
	var m obj
	_ = json.Unmarshal(r.Params, &m)
	return m
}

// promptText 返回 session/prompt 请求中全部 text 内容块的文本。
func promptText(r fakeacp.Record) string {
	text := ""
	for _, b := range asList(params(r)["prompt"]) {
		if blk := asObj(b); str(blk["type"]) == "text" {
			text += str(blk["text"])
		}
	}
	return text
}

// records 读取记录目录中的全部记录。
func (d *driver) records() (*fakeacp.Log, error) {
	log, err := fakeacp.ReadLogDir(d.recordDir)
	if err != nil {
		return nil, fmt.Errorf("读取 fake-kiro-cli 的记录失败：%v", err)
	}
	return log, nil
}

// recMark 返回此刻记录的位置；读取失败时返回空位置（之后的检查会读到全部记录）。
func (d *driver) recMark() recMark {
	log, err := d.records()
	if err != nil {
		return recMark{}
	}
	return markOf(log)
}

// expectReleased 确认 mark 之后插件打开过会话 sid，并在 timeout 内以 session/close 关闭了它（需求 9.6、9.7）。
func (d *driver) expectReleased(c *checker, sid string, m recMark, what string) {
	var log *fakeacp.Log
	var err error
	deadline := time.Now().Add(d.budget(5 * time.Second))
	for {
		log, err = d.records()
		if err == nil && len(opensSince(log, m, sid)) > 0 && !openNow(log, sid) {
			if n := closedOtherwise(log, m, sid); n > 0 {
				c.fail("%s：会话 %s 有 %d 次打开不是以 session/close 关闭的（例如随删除或进程退出才关闭）", what, sid, n)
			}
			return
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		c.fail("%s：%v", what, err)
		return
	}
	if len(opensSince(log, m, sid)) == 0 {
		c.fail("%s：Fake 的记录显示插件没有打开会话 %s（应以 session/load 或 session/new 打开）", what, sid)
		return
	}
	c.fail("%s：插件在 5 秒内没有以 session/close 关闭会话 %s（插件空闲时不得持有会话占用）", what, sid)
}

// expectNotLoaded 稍候确认 mark 之后插件没有打开会话 sid（sid 为空时指任何会话）。
func (d *driver) expectNotLoaded(c *checker, sid string, m recMark, what string) {
	time.Sleep(300 * time.Millisecond)
	log, err := d.records()
	if err != nil {
		c.fail("%s：%v", what, err)
		return
	}
	if opens := opensSince(log, m, sid); len(opens) > 0 {
		target := "任何会话"
		if sid != "" {
			target = "会话 " + sid
		}
		c.fail("%s 不应加载%s，但 Fake 的记录中有 %d 次 %s", what, target, len(opens), opens[0].Method)
	}
}
