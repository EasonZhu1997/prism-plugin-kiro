package fakeacp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// 本文件是 Fake 自测用的最小 JSON-RPC 客户端与夹具读取工具。它刻意独立于 internal/kiro。

const callTimeout = 10 * time.Second

// tmsg 是客户端从 stdout 读到的一条消息。
type tmsg struct {
	seq int
	raw json.RawMessage
	wireMsg
}

func (m tmsg) isResponse() bool { return m.Method == "" && hasID(m.ID) }

// kind 返回消息的类型：session/update 为 sessionUpdate（session_info_update 附加 /kind），
// 入站请求为 REQ:<方法>，其余通知为方法名。
func (m tmsg) kind() string {
	if m.Method == "session/update" {
		return updateKindOf(m.Params)
	}
	if m.Method != "" && hasID(m.ID) {
		return "REQ:" + m.Method
	}
	return m.Method
}

func updateKindOf(params json.RawMessage) string {
	var p struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Meta          struct {
				Kiro struct {
					Kind string `json:"kind"`
				} `json:"kiro"`
			} `json:"_meta"`
		} `json:"update"`
	}
	_ = json.Unmarshal(params, &p)
	k := p.Update.SessionUpdate
	if p.Update.Meta.Kiro.Kind != "" {
		k += "/" + p.Update.Meta.Kiro.Kind
	}
	return k
}

// update 返回 session/update 的 update 对象。
func (m tmsg) update() map[string]any {
	var p struct {
		Update map[string]any `json:"update"`
	}
	_ = json.Unmarshal(m.Params, &p)
	return p.Update
}

type tclient struct {
	t      *testing.T
	w      *World
	p      *Process
	mu     sync.Mutex
	nextID int
	inbox  []tmsg
	signal chan struct{}
	eof    bool
	// lastResp 是最近一次 call 收到的响应在收件箱中的下标。
	lastResp int
	// onPermission 非 nil 时自动回复 session/request_permission。
	onPermission func(params json.RawMessage) any
	stderrMu     sync.Mutex
	stderr       bytes.Buffer
	writeMu      sync.Mutex
}

// newClient 在 w 中启动一个实例（默认参数 acp --agent-engine=v3）并开始读取它的输出。
func newClient(t *testing.T, w *World, args ...string) *tclient {
	t.Helper()
	if len(args) == 0 {
		args = []string{"acp", "--agent-engine=v3"}
	}
	c := &tclient{t: t, w: w, p: w.Spawn(args...), signal: make(chan struct{})}
	go c.readStdout()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := c.p.Stderr.Read(buf)
			c.stderrMu.Lock()
			c.stderr.Write(buf[:n])
			c.stderrMu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = c.p.Kill()
	})
	return c
}

func (c *tclient) readStdout() {
	br := bufio.NewReaderSize(c.p.Stdout, 1<<16)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var m tmsg
			m.raw = append(json.RawMessage(nil), bytes.TrimSpace(line)...)
			if json.Unmarshal(line, &m.wireMsg) != nil {
				m.Method = "<无法解析的行>"
			}
			c.mu.Lock()
			m.seq = len(c.inbox)
			c.inbox = append(c.inbox, m)
			ch := c.signal
			c.signal = make(chan struct{})
			perm := c.onPermission
			c.mu.Unlock()
			close(ch)
			if perm != nil && m.Method == "session/request_permission" && hasID(m.ID) {
				c.reply(m.ID, perm(m.Params))
			}
		}
		if err != nil {
			c.mu.Lock()
			c.eof = true
			ch := c.signal
			c.signal = make(chan struct{})
			c.mu.Unlock()
			close(ch)
			return
		}
	}
}

// setPermission 设置自动回复审批的函数（nil 表示由测试手动回复）。
func (c *tclient) setPermission(fn func(params json.RawMessage) any) {
	c.mu.Lock()
	c.onPermission = fn
	c.mu.Unlock()
}

func (c *tclient) stderrText() string {
	c.stderrMu.Lock()
	defer c.stderrMu.Unlock()
	return c.stderr.String()
}

func (c *tclient) send(v any) {
	c.t.Helper()
	line, err := json.Marshal(v)
	if err != nil {
		c.t.Fatalf("编码失败：%v", err)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := c.p.Stdin.Write(append(line, '\n')); err != nil {
		c.t.Fatalf("写 stdin 失败：%v", err)
	}
}

// waitUntil 等待 cond 对收件箱成立，返回满足时的收件箱快照。
func (c *tclient) waitUntil(timeout time.Duration, what string, cond func(inbox []tmsg, eof bool) bool) []tmsg {
	c.t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		inbox, eof, ch := c.inbox, c.eof, c.signal
		c.mu.Unlock()
		if cond(inbox, eof) {
			return inbox
		}
		select {
		case <-ch:
		case <-deadline.C:
			c.t.Fatalf("等待超时：%s", what)
			return nil
		}
	}
}

func (c *tclient) mark() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.inbox)
}

// call 发送请求并等待响应，返回 result、错误与请求和响应之间收到的消息。
func (c *tclient) call(method string, params any) (json.RawMessage, *rpcError, []tmsg) {
	c.t.Helper()
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	start := c.mark()
	c.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	idRaw := json.RawMessage(fmt.Sprint(id))
	var resp tmsg
	inbox := c.waitUntil(callTimeout, method+" 的响应", func(inbox []tmsg, eof bool) bool {
		for _, m := range inbox[start:] {
			if m.isResponse() && bytes.Equal(m.ID, idRaw) {
				resp = m
				return true
			}
		}
		if eof {
			c.t.Fatalf("等待 %s 的响应时 stdout 已关闭", method)
		}
		return false
	})
	var during []tmsg
	for _, m := range inbox[start:resp.seq] {
		if !m.isResponse() {
			during = append(during, m)
		}
	}
	c.mu.Lock()
	c.lastResp = resp.seq
	c.mu.Unlock()
	if len(resp.Error) > 0 {
		var e rpcError
		if err := json.Unmarshal(resp.Error, &e); err != nil {
			c.t.Fatalf("解析错误对象失败：%v", err)
		}
		return nil, &e, during
	}
	return resp.Result, nil, during
}

// mustCall 与 call 相同，出错时测试失败。
func (c *tclient) mustCall(method string, params any) (json.RawMessage, []tmsg) {
	c.t.Helper()
	res, e, during := c.call(method, params)
	if e != nil {
		c.t.Fatalf("%s 返回错误：%d %s", method, e.Code, e.Message)
	}
	return res, during
}

func (c *tclient) notify(method string, params any) {
	c.t.Helper()
	c.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *tclient) reply(id json.RawMessage, result any) {
	line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, _ = c.p.Stdin.Write(append(line, '\n'))
}

func (c *tclient) replyError(id json.RawMessage, code int, message string) {
	line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, _ = c.p.Stdin.Write(append(line, '\n'))
}

// since 返回 mark 之后收到的消息（不含响应）。
func (c *tclient) since(mark int) []tmsg {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []tmsg
	for _, m := range c.inbox[mark:] {
		if !m.isResponse() {
			out = append(out, m)
		}
	}
	return out
}

// settle 等待输出静止（60 毫秒内没有新消息），让上一个调用在响应之后推送的通知先到齐，
// 避免它们被算进下一个调用的“响应之前的通知”。
func (c *tclient) settle() {
	c.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		ch := c.signal
		c.mu.Unlock()
		select {
		case <-ch:
		case <-time.After(60 * time.Millisecond):
			return
		}
	}
}

// afterLastResponse 等待最近一次响应之后出现 kind 类型的消息，返回响应之后到它为止的全部消息（不含响应）。
func (c *tclient) afterLastResponse(kind string) []tmsg {
	c.t.Helper()
	c.mu.Lock()
	from := c.lastResp + 1
	c.mu.Unlock()
	end := c.waitKind(from, kind).seq
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []tmsg
	for _, m := range c.inbox[from : end+1] {
		if !m.isResponse() {
			out = append(out, m)
		}
	}
	return out
}

// waitKind 等待 mark 之后出现某类型的消息并返回它。
func (c *tclient) waitKind(mark int, kind string) tmsg {
	c.t.Helper()
	var found tmsg
	c.waitUntil(callTimeout, "等待消息 "+kind, func(inbox []tmsg, eof bool) bool {
		for _, m := range inbox[mark:] {
			if m.kind() == kind {
				found = m
				return true
			}
		}
		if eof {
			c.t.Fatalf("等待 %s 时 stdout 已关闭", kind)
		}
		return false
	})
	return found
}

func (c *tclient) initialize() json.RawMessage {
	c.t.Helper()
	res, _ := c.mustCall("initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": "prism-plugin-kiro", "version": "0.1.0-test"},
	})
	return res
}

// newSession 调用 session/new 并返回 sessionId。
func (c *tclient) newSession(cwd string, kiroMeta map[string]any) string {
	c.t.Helper()
	params := map[string]any{"cwd": cwd, "mcpServers": []any{}}
	if kiroMeta != nil {
		params["_meta"] = map[string]any{"kiro": kiroMeta}
	}
	res, _ := c.mustCall("session/new", params)
	var r struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(res, &r)
	if r.SessionID == "" {
		c.t.Fatalf("session/new 没有返回 sessionId：%s", res)
	}
	return r.SessionID
}

func (c *tclient) load(sessionID, cwd string, replayLimit int) (json.RawMessage, []tmsg) {
	c.t.Helper()
	params := map[string]any{"sessionId": sessionID, "cwd": cwd, "mcpServers": []any{}}
	if replayLimit > 0 {
		params["_meta"] = map[string]any{"kiro": map[string]any{"replayLimit": replayLimit}}
	}
	return c.mustCall("session/load", params)
}

func textPrompt(sessionID, text string) map[string]any {
	return map[string]any{"sessionId": sessionID, "prompt": []any{map[string]any{"type": "text", "text": text}}}
}

// acceptOnce 自动以一次性允许回复审批。
func acceptOnce(json.RawMessage) any {
	return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "accept"}}
}

// kinds 返回消息类型序列；dropKiro 为 true 时去掉 `_kiro/*` 通知。
func kinds(msgs []tmsg, dropKiro bool) []string {
	var out []string
	for _, m := range msgs {
		k := m.kind()
		if dropKiro && strings.HasPrefix(k, "_kiro/") {
			continue
		}
		out = append(out, k)
	}
	return out
}

// collapse 合并相邻的相同项（实时片段的条数与时序有关，比对时只看顺序）。
func collapse(list []string) []string {
	var out []string
	for _, s := range list {
		if len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	return out
}

// normalizeKind 把夹具与 Fake 中的 session_info_update 写法统一为 kind 本身。
func normalizeKinds(list []string) []string {
	out := make([]string, len(list))
	for i, k := range list {
		out[i] = strings.TrimPrefix(k, "session_info_update/")
	}
	return out
}

// ---- 夹具 ----

type fixtureExchange struct {
	Step                       string            `json:"step"`
	Proc                       string            `json:"proc"`
	Kind                       string            `json:"kind"`
	Outcome                    string            `json:"outcome"`
	Request                    json.RawMessage   `json:"request"`
	Result                     json.RawMessage   `json:"result"`
	Error                      json.RawMessage   `json:"error"`
	Notifications              []json.RawMessage `json:"notifications"`
	NotificationsAfterResponse []json.RawMessage `json:"notificationsAfterResponse"`
}

func loadFixture(t *testing.T, name string) []fixtureExchange {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("读取夹具 %s 失败：%v", name, err)
	}
	var f struct {
		Exchanges []fixtureExchange `json:"exchanges"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("解析夹具 %s 失败：%v", name, err)
	}
	return f.Exchanges
}

func fixtureStep(t *testing.T, name, step string) fixtureExchange {
	t.Helper()
	for _, e := range loadFixture(t, name) {
		if e.Step == step {
			return e
		}
	}
	t.Fatalf("夹具 %s 中没有步骤 %s", name, step)
	return fixtureExchange{}
}

// fixtureMsgs 把夹具中的通知转成 tmsg，便于与 Fake 的输出用同样的方式比对。
func fixtureMsgs(raw []json.RawMessage) []tmsg {
	var out []tmsg
	for i, r := range raw {
		var m tmsg
		m.seq = i
		m.raw = r
		_ = json.Unmarshal(r, &m.wireMsg)
		out = append(out, m)
	}
	return out
}

// ---- 形状比对 ----

// shapeOf 把 JSON 值展开为“路径:类型”集合：对象按键展开，数组的元素合并到 [] 下，标量只记类型。
func shapeOf(raw json.RawMessage) map[string]bool {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return map[string]bool{"<无效 JSON>": true}
	}
	out := map[string]bool{}
	walkShape(v, "$", out)
	return out
}

func walkShape(v any, path string, out map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		out[path+":object"] = true
		for k, child := range x {
			walkShape(child, path+"."+k, out)
		}
	case []any:
		out[path+":array"] = true
		for _, child := range x {
			walkShape(child, path+"[]", out)
		}
	case string:
		out[path+":string"] = true
	case float64:
		out[path+":number"] = true
	case bool:
		out[path+":bool"] = true
	case nil:
		out[path+":null"] = true
	}
}

// withoutPrefixes 去掉以任一前缀开头的路径。
func withoutPrefixes(set map[string]bool, prefixes ...string) map[string]bool {
	out := map[string]bool{}
	for p := range set {
		skip := false
		for _, pre := range prefixes {
			if strings.HasPrefix(p, pre) {
				skip = true
				break
			}
		}
		if !skip {
			out[p] = true
		}
	}
	return out
}

// diffShapes 返回 want 有而 got 没有、以及 got 有而 want 没有的路径。
func diffShapes(want, got map[string]bool) (missing, extra []string) {
	for p := range want {
		if !got[p] {
			missing = append(missing, p)
		}
	}
	for p := range got {
		if !want[p] {
			extra = append(extra, p)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return missing, extra
}

// assertSameShape 断言两份 JSON 的形状一致（忽略以 ignore 中任一前缀开头的路径）。
func assertSameShape(t *testing.T, what string, fixture, fake json.RawMessage, ignore ...string) {
	t.Helper()
	missing, extra := diffShapes(withoutPrefixes(shapeOf(fixture), ignore...), withoutPrefixes(shapeOf(fake), ignore...))
	if len(missing) > 0 || len(extra) > 0 {
		t.Errorf("%s 的形状与夹具不一致：\n  Fake 缺少：%v\n  Fake 多出：%v", what, missing, extra)
	}
}

// unionShape 合并多条 JSON 的形状。
func unionShape(raws []json.RawMessage) map[string]bool {
	out := map[string]bool{}
	for _, r := range raws {
		for p := range shapeOf(r) {
			out[p] = true
		}
	}
	return out
}

// updatesByKind 按类型收集 session/update 的 update 对象（原始 JSON）。
func updatesByKind(msgs []tmsg) map[string][]json.RawMessage {
	out := map[string][]json.RawMessage{}
	for _, m := range msgs {
		if m.Method != "session/update" {
			continue
		}
		var p struct {
			Update json.RawMessage `json:"update"`
		}
		_ = json.Unmarshal(m.Params, &p)
		k := normalizeKinds([]string{m.kind()})[0]
		out[k] = append(out[k], p.Update)
	}
	return out
}

// kiroKeys 返回 update 的 `_meta.kiro` 键名（排序）。
func kiroKeys(update json.RawMessage) []string {
	var u struct {
		Meta struct {
			Kiro map[string]json.RawMessage `json:"kiro"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(update, &u)
	return sortedKeys(u.Meta.Kiro)
}

func readAllWithTimeout(r io.Reader, timeout time.Duration) (string, error) {
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(r)
		ch <- result{data, err}
	}()
	select {
	case res := <-ch:
		return string(res.data), res.err
	case <-time.After(timeout):
		return "", errors.New("读取超时")
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
