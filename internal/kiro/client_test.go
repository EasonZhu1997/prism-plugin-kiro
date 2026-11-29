package kiro

// 本文件以进程内的 Fake_ACP_Agent（conformance/fakeacp）为后端测试 ACPClient（任务 12.1）：分页、session/load
// 的参数与 replayWindow、session/close 与日志约定、history 的游标规则、未公布方法被拒、错误分类与映射、prompt 的
// 受理与取消、审批回复，以及临时 HOME 下不创建 ~/.kiro。测试辅助以 clientTest 前缀命名，避免与同包其他测试重名。

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const clientTestTimeout = 10 * time.Second

// clientTestPNG 是 1x1 的 PNG（base64），与 Fake 内置的图片相同。
const clientTestPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFBQIAX8jx0gAAAABJRU5ErkJggg=="

// clientTestLogBuf 是并发安全的日志缓冲，供捕获日志的 Logger 写入、测试按行读取。
type clientTestLogBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (w *clientTestLogBuf) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *clientTestLogBuf) lines() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Split(strings.TrimRight(w.b.String(), "\n"), "\n")
}

// clientTestObserved 是 CallObserver 收到的一次调用结果。
type clientTestObserved struct {
	method string
	err    error
}

// clientTestProvider 是测试用的 ConnProvider 与 CallObserver，相当于任务 14.1 Supervisor 的最小替身：在同一个
// World 中启动 Fake 实例并完成 initialize；当前实例退出后，下一次 Conn 启动新实例（会话存储共享）。
type clientTestProvider struct {
	world *fakeacp.World
	log   *redact.Logger

	mu       sync.Mutex
	proc     *fakeacp.Process
	conn     *Conn
	init     InitializeResult
	all      []*fakeacp.Process
	conns    []*Conn
	observed []clientTestObserved
}

func (p *clientTestProvider) Conn(ctx context.Context) (*Conn, InitializeResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn != nil && p.conn.Err() == nil {
		return p.conn, p.init, nil
	}
	proc := p.world.Spawn("acp", "--agent-engine=v3")
	conn := NewConn(proc.Stdout, proc.Stdin, ConnOptions{Logger: p.log})
	go func() { _, _ = io.Copy(io.Discard, proc.Stderr) }()
	p.all = append(p.all, proc)
	p.conns = append(p.conns, conn)
	params := map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": "prism-plugin-kiro", "version": "0.1.0"},
	}
	var init InitializeResult
	if err := conn.Call(ctx, MethodInitialize, params, &init); err != nil {
		return nil, InitializeResult{}, err
	}
	p.proc, p.conn, p.init = proc, conn, init
	return conn, init, nil
}

func (p *clientTestProvider) Current() (*Conn, InitializeResult, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn == nil || p.conn.Err() != nil {
		return nil, InitializeResult{}, false
	}
	return p.conn, p.init, true
}

func (p *clientTestProvider) Diagnostic() pluginbridge.Diagnostic {
	return pluginbridge.Diagnostic{State: "ready", Code: "ready", Component: "Kiro CLI"}
}

func (p *clientTestProvider) ObserveCall(method string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.observed = append(p.observed, clientTestObserved{method, err})
}

func (p *clientTestProvider) lastObserved() clientTestObserved {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.observed) == 0 {
		return clientTestObserved{}
	}
	return p.observed[len(p.observed)-1]
}

// crash 强制结束当前实例（模拟 kiro-cli 意外退出），等连接关闭后返回。
func (p *clientTestProvider) crash(t *testing.T) {
	t.Helper()
	p.mu.Lock()
	proc, conn := p.proc, p.conn
	p.mu.Unlock()
	if proc == nil {
		t.Fatal("还没有启动 Fake 实例")
	}
	_ = proc.Kill()
	select {
	case <-conn.Done():
	case <-time.After(clientTestTimeout):
		t.Fatal("实例结束后连接没有关闭")
	}
}

func (p *clientTestProvider) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
	for _, proc := range p.all {
		_ = proc.Stdin.Close()
		_ = proc.Kill()
	}
}

// clientTestUpdate 是 OnSessionUpdate 回调收到的一条更新。
type clientTestUpdate struct {
	sessionID string
	update    SessionUpdate
}

// clientTestRig 把 ACPClient、测试用 ConnProvider 与 Fake 的 World 组装在一起，并收集回调收到的更新。
type clientTestRig struct {
	t      *testing.T
	ctx    context.Context
	client *ACPClient
	prov   *clientTestProvider
	world  *fakeacp.World
	logs   *clientTestLogBuf

	mu      sync.Mutex
	updates []clientTestUpdate
}

func clientTestNewRig(t *testing.T, sc *fakeacp.Scenario) *clientTestRig {
	t.Helper()
	logs := &clientTestLogBuf{}
	log := redact.NewLogger(logs, redact.New())
	w := fakeacp.MustWorld(sc)
	prov := &clientTestProvider{world: w, log: log}
	t.Cleanup(prov.close)
	ctx, cancel := context.WithTimeout(context.Background(), clientTestTimeout)
	t.Cleanup(cancel)
	r := &clientTestRig{t: t, ctx: ctx, prov: prov, world: w, logs: logs}
	r.client = NewACPClient(prov, ClientOptions{Logger: log})
	r.client.OnSessionUpdate(func(sessionID string, u SessionUpdate) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.updates = append(r.updates, clientTestUpdate{sessionID, u})
	})
	return r
}

// updatesFor 返回回调收到的该会话的更新（按到达顺序）。
func (r *clientTestRig) updatesFor(sessionID string) []SessionUpdate {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []SessionUpdate
	for _, u := range r.updates {
		if u.sessionID == sessionID {
			out = append(out, u.update)
		}
	}
	return out
}

// lastCall 返回 Fake 收到的某方法的最后一个请求。
func (r *clientTestRig) lastCall(method string) fakeacp.Record {
	r.t.Helper()
	calls := r.world.Log().Calls(method)
	if len(calls) == 0 {
		r.t.Fatalf("Fake 没有收到 %s", method)
	}
	return calls[len(calls)-1]
}

// cwdOf 经 SessionList 取得会话记录的 cwd。
func (r *clientTestRig) cwdOf(sessionID string) string {
	r.t.Helper()
	list, err := r.client.SessionList(r.ctx)
	if err != nil {
		r.t.Fatalf("SessionList 失败：%v", err)
	}
	for _, s := range list {
		if s.SessionID == sessionID {
			return s.Cwd
		}
	}
	r.t.Fatalf("会话列表中没有 %s", sessionID)
	return ""
}

// waitClosed 等待通道关闭。
func clientTestWait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(clientTestTimeout):
		t.Fatalf("等待%s超时", what)
	}
}

func clientTestIsClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// clientTestTurn 是预置会话的一个历史 Turn：一条用户消息与一条回复。
func clientTestTurn(text string) fakeacp.TurnSpec {
	return fakeacp.TurnSpec{User: &fakeacp.UserSpec{Text: text}, Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "好的"}}}
}

func clientTestHasHan(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Han, r) })
}

// 覆盖：需求 8.1（不带 cwd 调用 session/list，沿 nextCursor 读完全部分页；条目的 cwd、标题、updatedAt 与
// _meta.kiro 的 agentMode、source、status、executionTarget 映射保真）
func TestClientSessionListPagination(t *testing.T) {
	r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true, ListPageSize: 2, Sessions: []fakeacp.SessionSpec{
		{SessionID: "sess_list-1", Cwd: "/workspace/a", Title: "第一个", UpdatedAt: "2026-01-01T00:05:00.000Z", Mode: "spec"},
		{SessionID: "sess_list-2", Cwd: "/workspace/b", Title: "第二个", UpdatedAt: "2026-01-01T00:04:00.000Z", Status: "in_progress"},
		{SessionID: "sess_list-3", Cwd: "/workspace/c", Title: "远程", UpdatedAt: "2026-01-01T00:03:00.000Z", Source: "remote"},
		{SessionID: "sess_list-4", Cwd: "/workspace/d", UpdatedAt: "2026-01-01T00:02:00.000Z", Status: "waiting_on_user"},
		{SessionID: "sess_list-5", Cwd: "/workspace/e", UpdatedAt: "2026-01-01T00:01:00.000Z", Status: "failed"},
	}})
	got, err := r.client.SessionList(r.ctx)
	if err != nil {
		t.Fatalf("SessionList 失败：%v", err)
	}
	var ids []string
	for _, s := range got {
		ids = append(ids, s.SessionID)
	}
	if want := []string{"sess_list-1", "sess_list-2", "sess_list-3", "sess_list-4", "sess_list-5"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("会话 = %v，应为全部 5 个 %v", ids, want)
	}
	first := got[0]
	if first.Cwd != "/workspace/a" || first.Title != "第一个" || first.AgentMode != "spec" || first.Source != "local" ||
		first.Status != "idle" || first.ExecutionTarget != "local" || !first.UpdatedAt.Equal(time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC)) {
		t.Errorf("第一个会话的字段 = %+v", first)
	}
	if got[1].Status != "in_progress" || got[3].Status != "waiting_on_user" || got[4].Status != "failed" {
		t.Errorf("status 应原样映射：%q %q %q", got[1].Status, got[3].Status, got[4].Status)
	}
	if got[2].Source != "remote" || got[2].ExecutionTarget != "cloud-sandbox" {
		t.Errorf("远程会话的 source 与 executionTarget = %q %q", got[2].Source, got[2].ExecutionTarget)
	}

	calls := r.world.Log().Calls(MethodSessionList)
	if len(calls) != 3 {
		t.Fatalf("5 个会话、每页 2 个应请求 3 页，实际 %d 次", len(calls))
	}
	for i, call := range calls {
		var p map[string]json.RawMessage
		if err := json.Unmarshal(call.Params, &p); err != nil {
			t.Fatalf("第 %d 页的参数不是对象：%s", i+1, call.Params)
		}
		if _, ok := p["cwd"]; ok {
			t.Errorf("session/list 不应带 cwd：%s", call.Params)
		}
		_, hasCursor := p["cursor"]
		if hasCursor != (i > 0) || len(p) > 1 {
			t.Errorf("第 %d 页的参数 = %s：第一页应为 {}，之后只带 cursor", i+1, call.Params)
		}
	}
}

// 覆盖：需求 9.3、17.10（session/load 传入 session/list 记录的 cwd、空 mcpServers 与 _meta.kiro.replayLimit；
// 结果保留所请求的 sessionId，带回 modes、configOptions 与 _meta.replayWindow；回放更新在响应之前交给回调；
// replayLimit 不大于 0 时用默认值，整个会话都回放时没有 replayWindow）
func TestClientSessionLoadParams(t *testing.T) {
	const sid = "sess_load-1"
	r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true, Sessions: []fakeacp.SessionSpec{{
		SessionID: sid, Cwd: "/workspace/project", Title: "加载", Mode: "quick-spec",
		Turns: []fakeacp.TurnSpec{clientTestTurn("第一轮"), clientTestTurn("第二轮"), clientTestTurn("第三轮")},
	}}})
	cwd := r.cwdOf(sid)

	res, err := r.client.SessionLoad(r.ctx, LoadSessionParams{SessionID: sid, Cwd: cwd, ReplayLimit: 4})
	if err != nil {
		t.Fatalf("SessionLoad 失败：%v", err)
	}
	var replayed int
	for _, u := range r.updatesFor(sid) {
		if u.IsReplay() {
			replayed++
		}
	}
	if replayed == 0 {
		t.Errorf("session/load 返回时，回调应已收到带回放标记的更新")
	}

	var p struct {
		SessionID  string          `json:"sessionId"`
		Cwd        string          `json:"cwd"`
		McpServers json.RawMessage `json:"mcpServers"`
		Meta       struct {
			Kiro struct {
				ReplayLimit *int `json:"replayLimit"`
			} `json:"kiro"`
		} `json:"_meta"`
	}
	call := r.lastCall(MethodSessionLoad)
	if err := json.Unmarshal(call.Params, &p); err != nil {
		t.Fatalf("解析 session/load 参数失败：%v", err)
	}
	if p.SessionID != sid || p.Cwd != cwd || string(p.McpServers) != "[]" || p.Meta.Kiro.ReplayLimit == nil || *p.Meta.Kiro.ReplayLimit != 4 {
		t.Errorf("session/load 参数 = %s", call.Params)
	}

	if res.SessionID != sid {
		t.Errorf("结果应保留所请求的 sessionId，实际 %q", res.SessionID)
	}
	if w := res.ReplayWindow; w == nil || !w.HasMore || w.OldestLoadedMessageID == "" {
		t.Errorf("replayLimit 小于会话行数时应有 replayWindow：%+v", w)
	}
	if res.Modes == nil || res.Modes.CurrentModeID != "quick-spec" || len(res.Modes.AvailableModes) == 0 {
		t.Errorf("modes = %+v", res.Modes)
	}
	var mode, autopilot *ConfigOption
	for i := range res.ConfigOptions {
		switch res.ConfigOptions[i].ID {
		case ConfigIDMode:
			mode = &res.ConfigOptions[i]
		case ConfigIDAutopilot:
			autopilot = &res.ConfigOptions[i]
		}
	}
	if mode == nil || mode.Category != ConfigCategoryMode || mode.CurrentValue != "quick-spec" || autopilot == nil || autopilot.CurrentValue != "on" {
		t.Errorf("configOptions 缺少 mode 或 autopilot：%+v", res.ConfigOptions)
	}
	if err := r.client.SessionClose(r.ctx, sid); err != nil {
		t.Fatalf("SessionClose 失败：%v", err)
	}

	full, err := r.client.SessionLoad(r.ctx, LoadSessionParams{SessionID: sid, Cwd: cwd})
	if err != nil {
		t.Fatalf("第二次 SessionLoad 失败：%v", err)
	}
	p.Meta.Kiro.ReplayLimit = nil
	if err := json.Unmarshal(r.lastCall(MethodSessionLoad).Params, &p); err != nil || p.Meta.Kiro.ReplayLimit == nil || *p.Meta.Kiro.ReplayLimit != DefaultReplayLimit {
		t.Errorf("replayLimit 不大于 0 时应传 %d：%s", DefaultReplayLimit, r.lastCall(MethodSessionLoad).Params)
	}
	if full.ReplayWindow != nil {
		t.Errorf("整个会话都回放时不应有 replayWindow：%+v", full.ReplayWindow)
	}
	if err := r.client.SessionClose(r.ctx, sid); err != nil {
		t.Fatalf("SessionClose 失败：%v", err)
	}
	if open := r.world.OpenSessions(); len(open) != 0 {
		t.Errorf("关闭后仍打开的会话 = %v", open)
	}
}

// 覆盖：需求 9.6、9.7（SessionClose 调用 session/close 释放会话占用）、需求 12.5（session/new 只在 _meta.kiro 中
// 传入明确选择的 modeId 与 modelId）；日志约定：session/new、session/load 与 session/close 成功后各写一条
// 中文 INFO 日志，字段为 method 与 session_id
func TestClientSessionLifecycleLogs(t *testing.T) {
	r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true})
	plain, err := r.client.SessionNew(r.ctx, NewSessionParams{Cwd: "/workspace/project"})
	if err != nil {
		t.Fatalf("SessionNew 失败：%v", err)
	}
	chosen, err := r.client.SessionNew(r.ctx, NewSessionParams{Cwd: "/workspace/project", ModeID: "spec", ModelID: "claude-sonnet-4.5"})
	if err != nil {
		t.Fatalf("带选择的 SessionNew 失败：%v", err)
	}
	if !strings.HasPrefix(plain.SessionID, "sess_") || plain.Modes == nil || len(plain.ConfigOptions) == 0 {
		t.Errorf("session/new 结果 = %+v", plain)
	}
	if chosen.Modes == nil || chosen.Modes.CurrentModeID != "spec" {
		t.Errorf("modeId 应生效：%+v", chosen.Modes)
	}
	calls := r.world.Log().Calls(MethodSessionNew)
	var first, second map[string]json.RawMessage
	_ = json.Unmarshal(calls[0].Params, &first)
	_ = json.Unmarshal(calls[1].Params, &second)
	if _, ok := first["_meta"]; ok || string(first["mcpServers"]) != "[]" || string(first["cwd"]) != `"/workspace/project"` {
		t.Errorf("没有选择时不应传 _meta：%s", calls[0].Params)
	}
	if got := string(second["_meta"]); got != `{"kiro":{"modeId":"spec","modelId":"claude-sonnet-4.5"}}` {
		t.Errorf("_meta = %s，应只含明确选择的 modeId 与 modelId", got)
	}

	for _, id := range []string{plain.SessionID, chosen.SessionID} {
		if err := r.client.SessionClose(r.ctx, id); err != nil {
			t.Fatalf("SessionClose(%s) 失败：%v", id, err)
		}
	}
	if _, err := r.client.SessionLoad(r.ctx, LoadSessionParams{SessionID: plain.SessionID, Cwd: "/workspace/project"}); err != nil {
		t.Fatalf("SessionLoad 失败：%v", err)
	}
	if err := r.client.SessionClose(r.ctx, plain.SessionID); err != nil {
		t.Fatalf("SessionClose 失败：%v", err)
	}

	count := func(method, id, msg string) int {
		n := 0
		for _, line := range r.logs.lines() {
			if strings.Contains(line, "method="+method) && strings.Contains(line, "session_id="+id) {
				if !strings.Contains(line, "level=INFO") || !strings.Contains(line, msg) {
					t.Errorf("会话日志应为含“%s”的 INFO：%s", msg, line)
				}
				n++
			}
		}
		return n
	}
	checks := []struct {
		method, id, msg string
		want            int
	}{
		{MethodSessionNew, plain.SessionID, "已新建会话", 1},
		{MethodSessionNew, chosen.SessionID, "已新建会话", 1},
		{MethodSessionLoad, plain.SessionID, "已加载会话", 1},
		{MethodSessionClose, plain.SessionID, "已关闭会话", 2},
		{MethodSessionClose, chosen.SessionID, "已关闭会话", 1},
	}
	for _, c := range checks {
		if got := count(c.method, c.id, c.msg); got != c.want {
			t.Errorf("method=%s session_id=%s 的日志 %d 条，应为 %d 条", c.method, c.id, got, c.want)
		}
	}
	log := r.world.Log()
	if open := log.OpenSessions(); len(open) != 0 {
		t.Errorf("仍打开的会话 = %v", open)
	}
	if unpaired := log.UnpairedOpens(); len(unpaired) != 0 {
		t.Errorf("没有以 session/close 配对的打开 = %+v", unpaired)
	}
}

// 覆盖：需求 17.10（_kiro/session/history 只以非空 beforeMessageId 调用：空游标返回错误且不发送任何请求；以
// replayWindow 的游标向前翻页，返回 updates、hasMore 与 oldestLoadedMessageId；limit 原样传递，不大于 0 时用默认值）
func TestClientReadHistoryCursor(t *testing.T) {
	const sid = "sess_hist-1"
	r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true, Sessions: []fakeacp.SessionSpec{{
		SessionID: sid, Cwd: "/workspace/project",
		Turns: []fakeacp.TurnSpec{clientTestTurn("第一轮"), clientTestTurn("第二轮"), clientTestTurn("第三轮")},
	}}})
	if _, err := r.client.ReadHistory(r.ctx, sid, "", 10); err == nil || !clientTestHasHan(err.Error()) {
		t.Fatalf("空游标应返回中文错误，实际 %v", err)
	}
	if reqs := r.world.Log().Requests(); len(reqs) != 0 {
		t.Fatalf("空游标不应启动进程或发出请求，Fake 收到 %d 个请求", len(reqs))
	}

	res, err := r.client.SessionLoad(r.ctx, LoadSessionParams{SessionID: sid, Cwd: r.cwdOf(sid), ReplayLimit: 4})
	if err != nil || res.ReplayWindow == nil {
		t.Fatalf("SessionLoad = %+v, %v", res.ReplayWindow, err)
	}
	cursor := res.ReplayWindow.OldestLoadedMessageID

	page, err := r.client.ReadHistory(r.ctx, sid, cursor, 0)
	if err != nil {
		t.Fatalf("ReadHistory 失败：%v", err)
	}
	var p struct {
		SessionID       string `json:"sessionId"`
		BeforeMessageID string `json:"beforeMessageId"`
		Limit           int    `json:"limit"`
	}
	call := r.lastCall(MethodKiroSessionHistory)
	if err := json.Unmarshal(call.Params, &p); err != nil || p.SessionID != sid || p.BeforeMessageID != cursor || p.Limit != DefaultReplayLimit {
		t.Errorf("history 参数 = %s", call.Params)
	}
	if page.HasMore || page.OldestLoadedMessageID == "" {
		t.Errorf("读到会话开头时 hasMore 应为 false 且有 oldestLoadedMessageId：%+v", page)
	}
	var users []string
	for _, u := range page.Updates {
		if u.IsReplay() {
			t.Errorf("history 的更新不应带回放标记：%+v", u)
		}
		if u.SessionUpdate == UpdateUserMessageChunk && u.Content != nil {
			users = append(users, u.Content.Text)
		}
	}
	if want := []string{"第一轮", "第二轮"}; !reflect.DeepEqual(users, want) {
		t.Errorf("游标之前的用户消息 = %v，应为 %v", users, want)
	}

	short, err := r.client.ReadHistory(r.ctx, sid, cursor, 2)
	if err != nil {
		t.Fatalf("ReadHistory(limit 2) 失败：%v", err)
	}
	if err := json.Unmarshal(r.lastCall(MethodKiroSessionHistory).Params, &p); err != nil || p.Limit != 2 {
		t.Errorf("limit 应原样传递：%s", r.lastCall(MethodKiroSessionHistory).Params)
	}
	if !short.HasMore || short.OldestLoadedMessageID == "" || len(short.Updates) == 0 {
		t.Errorf("limit 2 的一页应还有更早的内容：%+v", short)
	}
	if err := r.client.SessionClose(r.ctx, sid); err != nil {
		t.Fatalf("SessionClose 失败：%v", err)
	}
}

// 覆盖：需求 5.6（受能力约束的标准方法以 Initialize_Result 为准，Kiro 扩展以 Extension_Method_List 为准；
// 未公布时返回中文错误且不发送；删除优先用标准 session/delete，未公布时用 _kiro/session/delete）
func TestClientRejectsUnadvertisedMethods(t *testing.T) {
	const sid = "sess_adv-1"
	sessions := []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/project"}}

	t.Run("能力与扩展都未公布", func(t *testing.T) {
		r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true, Sessions: sessions, Initialize: fakeacp.InitializeSpec{
			LoadSession: fakeacp.Bool(false), List: fakeacp.Bool(false), Delete: fakeacp.Bool(false),
			Close: fakeacp.Bool(false), Image: fakeacp.Bool(false), ExtensionMethods: []string{},
		}})
		if _, err := r.client.EnsureStarted(r.ctx); err != nil {
			t.Fatalf("EnsureStarted 失败：%v", err)
		}
		ops := map[string]func() error{
			MethodSessionList: func() error { _, err := r.client.SessionList(r.ctx); return err },
			MethodSessionLoad: func() error {
				_, err := r.client.SessionLoad(r.ctx, LoadSessionParams{SessionID: sid, Cwd: "/workspace/project"})
				return err
			},
			MethodSessionClose:       func() error { return r.client.SessionClose(r.ctx, sid) },
			MethodSessionDelete:      func() error { return r.client.DeleteSession(r.ctx, sid) },
			MethodKiroSessionRename:  func() error { return r.client.RenameSession(r.ctx, sid, "新标题") },
			MethodKiroSessionHistory: func() error { _, err := r.client.ReadHistory(r.ctx, sid, "msg-1", 10); return err },
			MethodSessionSteer:       func() error { return r.client.Steer(r.ctx, sid, "补充说明") },
			"图片 prompt": func() error {
				_, err := r.client.Prompt(r.ctx, sid, []ContentBlock{TextBlock("看图"), ImageBlock("image/png", clientTestPNG)})
				return err
			},
		}
		for name, op := range ops {
			err := op()
			if !errors.Is(err, ErrNotAdvertised) || !clientTestHasHan(err.Error()) {
				t.Errorf("%s 未公布时应返回中文的 ErrNotAdvertised，实际 %v", name, err)
			}
		}
		log := r.world.Log()
		if got := log.Methods(); !reflect.DeepEqual(got, []string{MethodInitialize}) {
			t.Errorf("未公布的方法不应发送，Fake 收到 %v", got)
		}
		if bad := log.Unadvertised(); len(bad) != 0 {
			t.Errorf("调用了未公布的方法：%+v", bad)
		}
		if m := r.client.ExtensionMethods(); len(m) != 0 {
			t.Errorf("Extension_Method_List 应为空：%v", m)
		}
	})

	t.Run("默认公布时 steer 未公布、删除用标准方法", func(t *testing.T) {
		r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true, Sessions: sessions})
		if err := r.client.Steer(r.ctx, sid, "补充说明"); !errors.Is(err, ErrNotAdvertised) {
			t.Errorf("3.7.0 不公布 _session/steer，Steer 应被拒：%v", err)
		}
		if err := r.client.DeleteSession(r.ctx, sid); err != nil {
			t.Fatalf("DeleteSession 失败：%v", err)
		}
		log := r.world.Log()
		if log.Count(MethodSessionDelete) != 1 || log.Count(MethodKiroSessionDelete) != 0 || log.Count(MethodSessionSteer) != 0 {
			t.Errorf("请求序列 = %v", log.Methods())
		}
		if bad := log.Unadvertised(); len(bad) != 0 {
			t.Errorf("调用了未公布的方法：%+v", bad)
		}
	})

	t.Run("标准删除未公布时用扩展删除", func(t *testing.T) {
		r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true, Sessions: sessions, Initialize: fakeacp.InitializeSpec{Delete: fakeacp.Bool(false)}})
		if err := r.client.DeleteSession(r.ctx, sid); err != nil {
			t.Fatalf("DeleteSession 失败：%v", err)
		}
		log := r.world.Log()
		if log.Count(MethodSessionDelete) != 0 || log.Count(MethodKiroSessionDelete) != 1 || len(log.Unadvertised()) != 0 {
			t.Errorf("请求序列 = %v", log.Methods())
		}
		if info, _ := r.world.Session(sid); !info.Deleted {
			t.Errorf("会话应已删除")
		}
	})
}

// 覆盖：需求 9.4、4.6、7.13、14.12（-32000 错误按 data.errorType、没有 data 时按 message 映射为可识别的错误类型：
// SessionHeldElsewhereError 附持有方 clientInfo 名称、不含 pid，名称无法解析时省略括号；UsageLimitReachedError；
// 需要认证（SignInRequiredError、令牌无效、刷新失败）；其他错误保留 *ACPError）
func TestClientErrorMapping(t *testing.T) {
	const sid = "sess_err-1"

	t.Run("会话被其他客户端占用", func(t *testing.T) {
		r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true,
			Load: fakeacp.LoadSpec{TrailingDelayMs: 1, TrailingConfigUpdate: true, TrailingRepeat: 2},
			Sessions: []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/project",
				HeldBy: &fakeacp.HolderSpec{Name: "Kiro IDE", PID: 4242}}},
		})
		if _, err := r.client.SessionLoad(r.ctx, LoadSessionParams{SessionID: sid, Cwd: r.cwdOf(sid)}); err != nil {
			t.Fatalf("加载被占用的会话应成功：%v", err)
		}
		h, err := r.client.Prompt(r.ctx, sid, []ContentBlock{TextBlock("你好")})
		if err != nil {
			t.Fatalf("Prompt 失败：%v", err)
		}
		_, perr := h.Wait(r.ctx)
		var held *SessionHeldElsewhereError
		if !errors.As(perr, &held) || held.Holder != "Kiro IDE" {
			t.Fatalf("应为带持有方名称的 SessionHeldElsewhereError：%v", perr)
		}
		if want := "该会话正由其他 Kiro 客户端（Kiro IDE）打开，请先在那边关闭该会话，或在 Prism 中新建会话"; perr.Error() != want {
			t.Errorf("提示 = %q，应为 %q", perr.Error(), want)
		}
		if strings.Contains(perr.Error(), "4242") || strings.Contains(perr.Error(), "pid") {
			t.Errorf("提示不应含 pid：%q", perr.Error())
		}
		var acp *ACPError
		if ClassifyError(perr) != ErrorKindSessionHeldElsewhere || !errors.As(perr, &acp) || acp.Code != CodeServerError {
			t.Errorf("分类 = %q，原始错误 = %+v", ClassifyError(perr), acp)
		}
		if clientTestIsClosed(h.Acked()) {
			t.Errorf("被拒的 prompt 没有受理；load 尾随的状态更新也不算受理")
		}
		if err := r.client.SessionClose(r.ctx, sid); err != nil {
			t.Fatalf("SessionClose 失败：%v", err)
		}
	})

	t.Run("持有方名称无法解析", func(t *testing.T) {
		r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true, Faults: []fakeacp.Fault{{Method: MethodSessionPrompt, Error: &fakeacp.ErrorSpec{
			Code: CodeServerError, Message: "This session is loaded in another program which owns its execution.",
			Data: json.RawMessage(`{"errorType":"SessionHeldElsewhereError","retryErrorType":"CLIENT_ERROR"}`),
		}}}})
		h, err := r.client.Prompt(r.ctx, sid, []ContentBlock{TextBlock("你好")})
		if err != nil {
			t.Fatalf("Prompt 失败：%v", err)
		}
		_, perr := h.Wait(r.ctx)
		var held *SessionHeldElsewhereError
		if !errors.As(perr, &held) || held.Holder != "" {
			t.Fatalf("应为没有持有方名称的 SessionHeldElsewhereError：%v", perr)
		}
		if want := "该会话正由其他 Kiro 客户端打开，请先在那边关闭该会话，或在 Prism 中新建会话"; perr.Error() != want {
			t.Errorf("名称无法解析时应省略括号：%q", perr.Error())
		}
	})

	t.Run("额度用尽", func(t *testing.T) {
		r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true,
			Sessions: []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/project"}},
			Prompt:   fakeacp.PromptSpec{Default: &fakeacp.TurnSpec{Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetUsageLimit}}},
		})
		if _, err := r.client.SessionLoad(r.ctx, LoadSessionParams{SessionID: sid, Cwd: r.cwdOf(sid)}); err != nil {
			t.Fatalf("SessionLoad 失败：%v", err)
		}
		h, err := r.client.Prompt(r.ctx, sid, []ContentBlock{TextBlock("你好")})
		if err != nil {
			t.Fatalf("Prompt 失败：%v", err)
		}
		_, perr := h.Wait(r.ctx)
		var usage *UsageLimitReachedError
		if !errors.As(perr, &usage) || perr.Error() != "Kiro 账户本月用量已达上限，请升级套餐或下月再试" {
			t.Fatalf("应为 UsageLimitReachedError 与固定提示：%v", perr)
		}
		if ClassifyError(perr) != ErrorKindUsageLimitReached || !clientTestIsClosed(h.Acked()) {
			t.Errorf("额度错误在受理之后返回：分类 %q，受理 %v", ClassifyError(perr), clientTestIsClosed(h.Acked()))
		}
		if err := r.client.SessionClose(r.ctx, sid); err != nil {
			t.Fatalf("SessionClose 失败：%v", err)
		}
	})

	for _, state := range []string{fakeacp.AuthSignedOut, fakeacp.AuthTokenInvalid, fakeacp.AuthRefreshFailed} {
		t.Run("需要认证/"+state, func(t *testing.T) {
			r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true, Auth: fakeacp.AuthSpec{State: state}})
			_, err := r.client.SessionList(r.ctx)
			var auth *AuthRequiredError
			if !errors.As(err, &auth) || !strings.Contains(err.Error(), "kiro-cli login") || ClassifyError(err) != ErrorKindAuthRequired {
				t.Fatalf("应为提示 kiro-cli login 的 AuthRequiredError：%v", err)
			}
			if obs := r.prov.lastObserved(); obs.method != MethodSessionList || ClassifyError(obs.err) != ErrorKindAuthRequired {
				t.Errorf("CallObserver 应收到 session/list 的认证错误：%+v", obs)
			}
			r.world.SetAuth(fakeacp.AuthSignedIn)
			if _, err := r.client.SessionList(r.ctx); err != nil {
				t.Fatalf("登录后 SessionList 应成功：%v", err)
			}
			if obs := r.prov.lastObserved(); obs.method != MethodSessionList || obs.err != nil {
				t.Errorf("CallObserver 应收到 session/list 成功：%+v", obs)
			}
			if n := r.world.Log().Count("authenticate"); n != 0 {
				t.Errorf("插件不应调用认证方法，调用了 %d 次", n)
			}
		})
	}

	t.Run("其他错误", func(t *testing.T) {
		r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true, Faults: []fakeacp.Fault{
			{Method: MethodSessionList, Times: 1, Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetInternal}},
			{Method: MethodSessionList, Times: 1, Error: &fakeacp.ErrorSpec{Code: CodeServerError, Message: "Something else went wrong",
				Data: json.RawMessage(`{"errorType":"ValidationError"}`)}},
		}})
		for _, code := range []int{-32603, CodeServerError} {
			_, err := r.client.SessionList(r.ctx)
			var acp *ACPError
			if !errors.As(err, &acp) || acp.Code != code || ClassifyError(err) != ErrorKindOther || typedKind(err) != ErrorKindNone {
				t.Errorf("错误码 %d 应保留为未分类的 *ACPError：%v", code, err)
			}
		}
	})
}

// 覆盖：需求 14.2、15.3、11.1、11.2（session/prompt 的内容字段名为 prompt，含 text 与带 mimeType 的 base64 image；
// 受理信号先于响应，没有受理更新时成功响应也算受理；Turn 以 prompt 的响应结束；session/cancel 之后 prompt 以
// cancelled 结束）
func TestClientPromptAckAndCancel(t *testing.T) {
	r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true, Prompt: fakeacp.PromptSpec{Rules: []fakeacp.PromptRule{
		{TextContains: "[长任务]", Turn: fakeacp.TurnSpec{Hang: true, Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "1, 2, 3"}}}},
		{TextContains: "[静默]", Turn: fakeacp.TurnSpec{Ack: fakeacp.AckNone, NoLeadingConfigUpdate: true}},
	}}})
	cfg, err := r.client.SessionNew(r.ctx, NewSessionParams{Cwd: "/workspace/project"})
	if err != nil {
		t.Fatalf("SessionNew 失败：%v", err)
	}
	sid := cfg.SessionID

	h, err := r.client.Prompt(r.ctx, sid, []ContentBlock{TextBlock("请看图"), ImageBlock("image/png", clientTestPNG)})
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	if h.SessionID() != sid {
		t.Errorf("句柄的会话 = %q", h.SessionID())
	}
	clientTestWait(t, h.Acked(), " prompt 受理")
	var acked bool
	for _, u := range r.updatesFor(sid) {
		acked = acked || (u.InfoKind() == InfoUserMessageIDAssigned && u.AcknowledgesPrompt())
	}
	if !acked {
		t.Errorf("受理时回调应已收到 user_message_id_assigned")
	}
	if res, err := h.Wait(r.ctx); err != nil || res.StopReason != StopReasonEndTurn {
		t.Fatalf("Turn 结果 = %+v, %v", res, err)
	}
	var p map[string]json.RawMessage
	_ = json.Unmarshal(r.lastCall(MethodSessionPrompt).Params, &p)
	var blocks []ContentBlock
	if _, ok := p["content"]; ok || json.Unmarshal(p["prompt"], &blocks) != nil {
		t.Fatalf("内容字段名应为 prompt：%s", r.lastCall(MethodSessionPrompt).Params)
	}
	if want := []ContentBlock{TextBlock("请看图"), ImageBlock("image/png", clientTestPNG)}; !reflect.DeepEqual(blocks, want) {
		t.Errorf("prompt = %+v，应为 %+v", blocks, want)
	}

	quiet, err := r.client.Prompt(r.ctx, sid, []ContentBlock{TextBlock("[静默]")})
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	if res, err := quiet.Wait(r.ctx); err != nil || res.StopReason != StopReasonEndTurn || !clientTestIsClosed(quiet.Acked()) {
		t.Errorf("没有受理更新时，成功响应也应算受理：%+v, %v, acked=%v", res, err, clientTestIsClosed(quiet.Acked()))
	}

	long, err := r.client.Prompt(r.ctx, sid, []ContentBlock{TextBlock("[长任务] 数到 100")})
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	clientTestWait(t, long.Acked(), "长任务受理")
	if _, err := long.Result(); err == nil {
		t.Errorf("Turn 结束之前 Result 应返回错误")
	}
	if err := r.client.Cancel(r.ctx, sid); err != nil {
		t.Fatalf("Cancel 失败：%v", err)
	}
	if res, err := long.Wait(r.ctx); err != nil || res.StopReason != StopReasonCancelled {
		t.Fatalf("取消后的结果 = %+v, %v", res, err)
	}
	cancels := r.world.Log().NotificationsIn(MethodSessionCancel)
	if len(cancels) != 1 || cancels[0].SessionID != sid {
		t.Errorf("session/cancel 通知 = %+v", cancels)
	}
	if err := r.client.SessionClose(r.ctx, sid); err != nil {
		t.Fatalf("SessionClose 失败：%v", err)
	}
}

// 覆盖：需求 16.4、16.5、16.8（RespondPermission 只回复 outcome：选择 allow_always 也只是
// {"outcome":{"outcome":"selected","optionId":...}}，不附 consent；optionId 必须来自该请求；每个请求只回复一次；
// 没有审批回调时以 cancelled 回复）、需求 5.8（审批请求与工具调用更新带同一 toolCallId）
func TestClientPermissionReplies(t *testing.T) {
	r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true, Catalog: fakeacp.CatalogSpec{DefaultAutopilot: "off"},
		Prompt: fakeacp.PromptSpec{Default: &fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepTool, Title: "写入文件", Command: "echo hello > a.txt"},
			{Type: fakeacp.StepMessage, Text: "完成"},
		}}}})
	approvals := make(chan ApprovalRequest, 4)
	r.client.OnPermissionRequest(func(req ApprovalRequest) { approvals <- req })
	cfg, err := r.client.SessionNew(r.ctx, NewSessionParams{Cwd: "/workspace/project"})
	if err != nil {
		t.Fatalf("SessionNew 失败：%v", err)
	}
	sid := cfg.SessionID

	h, err := r.client.Prompt(r.ctx, sid, []ContentBlock{TextBlock("写文件")})
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	var req ApprovalRequest
	select {
	case req = <-approvals:
	case <-time.After(clientTestTimeout):
		t.Fatal("没有收到审批请求")
	}
	if req.SessionID != sid || req.RequestID == "" || req.ToolCall.Title != "echo hello > a.txt" || req.Command != "echo hello > a.txt" ||
		!strings.HasPrefix(req.ToolCall.ToolCallID, "run_command_") || len(req.Options) != 4 {
		t.Fatalf("审批请求 = %+v", req)
	}
	if want := (PermissionOption{OptionID: "always-accept", Name: "Always allow", Kind: PermissionAllowAlways}); req.Options[1] != want {
		t.Errorf("第二个选项 = %+v", req.Options[1])
	}
	var linked bool
	for _, u := range r.updatesFor(sid) {
		linked = linked || (u.SessionUpdate == UpdateToolCall && u.ToolCallID == req.ToolCall.ToolCallID && u.Title == "写入文件")
	}
	if !linked {
		t.Errorf("tool_call 更新应带与审批请求相同的 toolCallId")
	}

	for _, bad := range []PermissionOutcome{SelectedOutcome("not-an-option"), {Outcome: OutcomeSelected}, {Outcome: "allow"}} {
		if err := r.client.RespondPermission(r.ctx, req.RequestID, bad); err == nil {
			t.Errorf("无效的回复 %+v 应被拒", bad)
		}
	}
	if n := len(r.world.Log().PermissionReplies()); n != 0 {
		t.Fatalf("无效的回复不应写出，Fake 收到 %d 个回复", n)
	}
	if err := r.client.RespondPermission(r.ctx, req.RequestID, SelectedOutcome("always-accept")); err != nil {
		t.Fatalf("RespondPermission 失败：%v", err)
	}
	if res, err := h.Wait(r.ctx); err != nil || res.StopReason != StopReasonEndTurn {
		t.Fatalf("Turn 结果 = %+v, %v", res, err)
	}
	if err := r.client.RespondPermission(r.ctx, req.RequestID, CancelledOutcome()); err == nil {
		t.Errorf("同一审批请求只能回复一次")
	}

	r.client.OnPermissionRequest(nil)
	h2, err := r.client.Prompt(r.ctx, sid, []ContentBlock{TextBlock("再写一次")})
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	if _, err := h2.Wait(r.ctx); err != nil {
		t.Fatalf("没有审批回调时 Turn 应照常结束：%v", err)
	}
	replies := r.world.Log().PermissionReplies()
	if len(replies) != 2 {
		t.Fatalf("Fake 收到 %d 个审批回复，应为 2 个", len(replies))
	}
	for i, want := range []string{`{"outcome":{"optionId":"always-accept","outcome":"selected"}}`, `{"outcome":{"outcome":"cancelled"}}`} {
		var got any
		_ = json.Unmarshal(replies[i].Result, &got)
		normalized, _ := json.Marshal(got)
		if string(normalized) != want {
			t.Errorf("第 %d 个回复 = %s，应只含 outcome：%s", i+1, replies[i].Result, want)
		}
	}
	if err := r.client.SessionClose(r.ctx, sid); err != nil {
		t.Fatalf("SessionClose 失败：%v", err)
	}
}

// 覆盖：需求 4.4（进程重启后的新连接同样在发出第一个 session/load 之前注册 session/update 与
// session/request_permission 的处理器：回放更新照常交给回调）
func TestClientReattachesAfterRestart(t *testing.T) {
	const sid = "sess_restart-1"
	r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true, Sessions: []fakeacp.SessionSpec{{
		SessionID: sid, Cwd: "/workspace/project", Turns: []fakeacp.TurnSpec{clientTestTurn("重启前")},
	}}})
	cwd := r.cwdOf(sid)
	r.prov.crash(t)
	if _, ok := r.client.Initialized(); ok {
		t.Errorf("进程退出后 Initialized 应为 false")
	}
	if err := r.client.SessionClose(r.ctx, sid); err != nil {
		t.Errorf("进程未运行时 SessionClose 应直接返回 nil：%v", err)
	}
	if _, err := r.client.SessionLoad(r.ctx, LoadSessionParams{SessionID: sid, Cwd: cwd}); err != nil {
		t.Fatalf("重启后 SessionLoad 失败：%v", err)
	}
	var replayed int
	for _, u := range r.updatesFor(sid) {
		if u.IsReplay() {
			replayed++
		}
	}
	if replayed == 0 {
		t.Errorf("新连接上的回放更新应交给回调")
	}
	if n := len(r.world.Log().Starts()); n != 2 {
		t.Errorf("应启动 2 个实例，实际 %d 个", n)
	}
	if err := r.client.SessionClose(r.ctx, sid); err != nil {
		t.Fatalf("SessionClose 失败：%v", err)
	}
}

// 覆盖：需求 9.1、9.2（插件只经 ACP 与 Kiro 交互：在临时 HOME 下走完列表、新建、prompt、加载、历史、重命名、
// 关闭与删除之后，插件没有创建 ~/.kiro，临时 HOME 中没有任何文件）
func TestClientDoesNotTouchKiroHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	r := clientTestNewRig(t, &fakeacp.Scenario{Quiet: true})
	cfg, err := r.client.SessionNew(r.ctx, NewSessionParams{Cwd: "/workspace/project"})
	if err != nil {
		t.Fatalf("SessionNew 失败：%v", err)
	}
	sid := cfg.SessionID
	h, err := r.client.Prompt(r.ctx, sid, []ContentBlock{TextBlock("你好")})
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	if _, err := h.Wait(r.ctx); err != nil {
		t.Fatalf("Turn 失败：%v", err)
	}
	if err := r.client.SessionClose(r.ctx, sid); err != nil {
		t.Fatalf("SessionClose 失败：%v", err)
	}
	res, err := r.client.SessionLoad(r.ctx, LoadSessionParams{SessionID: sid, Cwd: r.cwdOf(sid), ReplayLimit: 2})
	if err != nil || res.ReplayWindow == nil {
		t.Fatalf("SessionLoad = %+v, %v", res.ReplayWindow, err)
	}
	if _, err := r.client.ReadHistory(r.ctx, sid, res.ReplayWindow.OldestLoadedMessageID, 0); err != nil {
		t.Fatalf("ReadHistory 失败：%v", err)
	}
	if err := r.client.RenameSession(r.ctx, sid, "临时会话"); err != nil {
		t.Fatalf("RenameSession 失败：%v", err)
	}
	if err := r.client.SessionClose(r.ctx, sid); err != nil {
		t.Fatalf("SessionClose 失败：%v", err)
	}
	if err := r.client.DeleteSession(r.ctx, sid); err != nil {
		t.Fatalf("DeleteSession 失败：%v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".kiro")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("插件不应创建 ~/.kiro：%v", err)
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("临时 HOME 中出现了 %s", e.Name())
	}
}

// 覆盖：需求 9.2（会话文件与 session-leases 的读写全部交给 Kiro CLI：插件的非测试源码中没有任何字符串字面量
// 引用 session-leases）
func TestClientSourceDoesNotReferenceSessionLeases(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	files := 0
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Errorf("解析 %s 失败：%v", path, err)
				return nil
			}
			files++
			ast.Inspect(f, func(n ast.Node) bool {
				if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING &&
					strings.Contains(strings.ToLower(lit.Value), "session-leases") {
					t.Errorf("%s 引用了 session-leases：%s", fset.Position(lit.Pos()), lit.Value)
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("遍历 %s 失败：%v", dir, err)
		}
	}
	if files == 0 {
		t.Fatal("没有找到任何非测试源码")
	}
}
