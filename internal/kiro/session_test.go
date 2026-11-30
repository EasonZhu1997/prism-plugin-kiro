package kiro

// 本文件以进程内的 Fake_ACP_Agent（conformance/fakeacp）为后端测试 SessionManager（任务 15.1）：受理判定、Turn 结束
// 判定与收尾顺序、终态记录的保留、回放与 Synthetic_Closure 的标注、Option_Catalog 的更新与 toolCallId 关联。使用计数、
// 进程退出、中断、关闭与分发隔离见 session_lease_test.go。测试辅助以 sessTest 前缀命名，避免与同包其他测试重名。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const sessTestTimeout = 10 * time.Second

// 回调事件的种类（sessTestEvent.kind）。
const (
	sessTestUpdate    = "update"
	sessTestTurnEnded = "turn_ended"
	sessTestApproval  = "approval"
	sessTestSettled   = "settled"
	sessTestCatalog   = "catalog"
)

// sessTestLogBuf 是并发安全的日志缓冲。
type sessTestLogBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (w *sessTestLogBuf) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *sessTestLogBuf) lines() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Split(strings.TrimRight(w.b.String(), "\n"), "\n")
}

// sessTestProvider 是测试用的 ConnProvider，相当于任务 14.1 Supervisor 的最小替身：在同一个 World 中启动 Fake 实例并
// 完成 initialize；当前实例退出后，下一次 Conn 启动新实例（会话存储共享）。
type sessTestProvider struct {
	world *fakeacp.World
	log   *redact.Logger

	mu    sync.Mutex
	proc  *fakeacp.Process
	conn  *Conn
	init  InitializeResult
	all   []*fakeacp.Process
	conns []*Conn
}

func (p *sessTestProvider) Conn(ctx context.Context) (*Conn, InitializeResult, error) {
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

func (p *sessTestProvider) Current() (*Conn, InitializeResult, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn == nil || p.conn.Err() != nil {
		return nil, InitializeResult{}, false
	}
	return p.conn, p.init, true
}

func (p *sessTestProvider) Diagnostic() pluginbridge.Diagnostic {
	return pluginbridge.Diagnostic{State: "ready", Code: "ready", Component: "Kiro CLI"}
}

// crash 强制结束当前实例（模拟 kiro-cli 意外退出），等连接关闭后返回。
func (p *sessTestProvider) crash(t *testing.T) {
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
	case <-time.After(sessTestTimeout):
		t.Fatal("实例结束后连接没有关闭")
	}
}

func (p *sessTestProvider) close() {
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

// sessTestClock 是可以手动拨动的时钟，供 SessionManagerConfig.Now 使用。
type sessTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *sessTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *sessTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// sessTestEvent 是回调收到的一个事件。
type sessTestEvent struct {
	kind     string
	session  string
	update   LiveUpdate
	record   TurnRecord
	approval Approval
	settled  ApprovalSettlement
	catalog  CatalogChange
}

// sessTestRecorder 按回调的调用顺序记录事件；可以让某个会话的 Update 回调阻塞，验证会话之间互不影响。
type sessTestRecorder struct {
	mu      sync.Mutex
	events  []sessTestEvent
	changed chan struct{}
	gates   map[string]chan struct{}
}

func sessTestNewRecorder() *sessTestRecorder {
	return &sessTestRecorder{changed: make(chan struct{}), gates: map[string]chan struct{}{}}
}

func (r *sessTestRecorder) add(e sessTestEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
	close(r.changed)
	r.changed = make(chan struct{})
}

// block 让该会话的 Update 回调在 gate 关闭之前阻塞（阻塞发生在记录之前）。
func (r *sessTestRecorder) block(sessionID string, gate chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gates[sessionID] = gate
}

func (r *sessTestRecorder) hooks() SessionHooks {
	return SessionHooks{
		Update: func(u LiveUpdate) {
			r.mu.Lock()
			gate := r.gates[u.SessionID]
			r.mu.Unlock()
			if gate != nil {
				<-gate
			}
			r.add(sessTestEvent{kind: sessTestUpdate, session: u.SessionID, update: u})
		},
		TurnEnded: func(rec TurnRecord) {
			r.add(sessTestEvent{kind: sessTestTurnEnded, session: rec.SessionID, record: rec})
		},
		ApprovalRequested: func(a Approval) {
			r.add(sessTestEvent{kind: sessTestApproval, session: a.SessionID, approval: a})
		},
		ApprovalSettled: func(s ApprovalSettlement) {
			r.add(sessTestEvent{kind: sessTestSettled, session: s.SessionID, settled: s})
		},
		CatalogChanged: func(c CatalogChange) {
			r.add(sessTestEvent{kind: sessTestCatalog, session: c.SessionID, catalog: c})
		},
	}
}

func (r *sessTestRecorder) snapshot() []sessTestEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// wait 等待已记录的事件满足 cond，返回满足时的快照。
func (r *sessTestRecorder) wait(t *testing.T, what string, cond func([]sessTestEvent) bool) []sessTestEvent {
	t.Helper()
	deadline := time.After(sessTestTimeout)
	for {
		r.mu.Lock()
		events := slices.Clone(r.events)
		changed := r.changed
		r.mu.Unlock()
		if cond(events) {
			return events
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("等待%s超时；已收到的事件：%s", what, sessTestDescribe(events))
		}
	}
}

// sessTestOf 返回某种类、某会话的事件。
func sessTestOf(events []sessTestEvent, kind, sessionID string) []sessTestEvent {
	var out []sessTestEvent
	for _, e := range events {
		if e.kind == kind && e.session == sessionID {
			out = append(out, e)
		}
	}
	return out
}

func sessTestDescribe(events []sessTestEvent) string {
	var parts []string
	for _, e := range events {
		desc := e.kind + "@" + e.session
		if e.kind == sessTestUpdate {
			desc += "(" + sessTestKindOf(e.update.Update) + ")"
		}
		parts = append(parts, desc)
	}
	return strings.Join(parts, ", ")
}

// sessTestKindOf 返回更新的类型，session_info_update 附加 /<kind>（与 fakeacp.Record.UpdateKind 的写法相同）。
func sessTestKindOf(u SessionUpdate) string {
	if u.SessionUpdate == UpdateSessionInfo && u.Meta.Kiro.Kind != "" {
		return u.SessionUpdate + "/" + u.Meta.Kiro.Kind
	}
	return u.SessionUpdate
}

// sessTestRig 把 SessionManager、ACPClient、测试用 ConnProvider 与 Fake 的 World 组装在一起。
type sessTestRig struct {
	t      *testing.T
	ctx    context.Context
	world  *fakeacp.World
	prov   *sessTestProvider
	client *ACPClient
	m      *SessionManager
	rec    *sessTestRecorder
	logs   *sessTestLogBuf
}

func sessTestNewRig(t *testing.T, sc *fakeacp.Scenario, opts ...func(*SessionManagerConfig)) *sessTestRig {
	t.Helper()
	logs := &sessTestLogBuf{}
	log := redact.NewLogger(logs, redact.New())
	w := fakeacp.MustWorld(sc)
	prov := &sessTestProvider{world: w, log: log}
	ctx, cancel := context.WithTimeout(context.Background(), 3*sessTestTimeout)
	client := NewACPClient(prov, ClientOptions{Logger: log})
	cfg := SessionManagerConfig{Client: client, Logger: log}
	for _, o := range opts {
		o(&cfg)
	}
	m := NewSessionManager(cfg)
	rec := sessTestNewRecorder()
	m.SetHooks(rec.hooks())
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), sessTestTimeout)
		_ = m.Close(cctx)
		ccancel()
		prov.close()
		cancel()
	})
	return &sessTestRig{t: t, ctx: ctx, world: w, prov: prov, client: client, m: m, rec: rec, logs: logs}
}

// cwdOf 经 session/list 取得会话记录的 cwd（session/load 必须原样传回）。
func (r *sessTestRig) cwdOf(sessionID string) string {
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

// prompt 以文本发起 Turn。
func (r *sessTestRig) prompt(sessionID, cwd, text string) (*Turn, error) {
	return r.m.Prompt(r.ctx, PromptParams{SessionID: sessionID, Cwd: cwd, Prompt: []ContentBlock{TextBlock(text)}})
}

// updatesMatching 等待该会话中至少 n 条满足 match 的 Update 事件，返回满足的全部事件（按送达顺序）。按内容而不是
// 按位置匹配：之前排进队列、尚未送达的事件不会被误认。
func (r *sessTestRig) updatesMatching(sessionID string, n int, what string, match func(LiveUpdate) bool) []LiveUpdate {
	r.t.Helper()
	var out []LiveUpdate
	r.rec.wait(r.t, what, func(events []sessTestEvent) bool {
		out = out[:0]
		for _, e := range sessTestOf(events, sessTestUpdate, sessionID) {
			if match(e.update) {
				out = append(out, e.update)
			}
		}
		return len(out) >= n
	})
	return out
}

// sessTestConfigUpdate 匹配 configId 的当前值为 value 的 config_option_update。
func sessTestConfigUpdate(configID, value string) func(LiveUpdate) bool {
	return func(u LiveUpdate) bool {
		if u.Update.SessionUpdate != UpdateConfigOption {
			return false
		}
		for _, o := range u.Update.ConfigOptions {
			if o.ID == configID {
				return o.CurrentValue == value
			}
		}
		return false
	}
}

// sessTestModeUpdate 匹配当前模式为 modeID 的 current_mode_update。
func sessTestModeUpdate(modeID string) func(LiveUpdate) bool {
	return func(u LiveUpdate) bool {
		return u.Update.SessionUpdate == UpdateCurrentMode && u.Update.CurrentModeID == modeID
	}
}

// sessTestCallsFor 返回 Fake 收到的、该会话的某方法请求。
func sessTestCallsFor(log *fakeacp.Log, method, sessionID string) []fakeacp.Record {
	var out []fakeacp.Record
	for _, rec := range log.Calls(method) {
		if rec.SessionID == sessionID {
			out = append(out, rec)
		}
	}
	return out
}

// sessTestWaitLog 等待 Fake 的记录满足 cond。
func sessTestWaitLog(t *testing.T, w *fakeacp.World, what string, cond func(*fakeacp.Log) bool) *fakeacp.Log {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), sessTestTimeout)
	defer cancel()
	log, err := w.WaitLog(ctx, cond)
	if err != nil {
		t.Fatalf("等待 Fake 记录%s超时", what)
	}
	return log
}

// sessTestEventually 轮询 cond 直到为 true。
func sessTestEventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(sessTestTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("等待%s超时", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func sessTestWaitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(sessTestTimeout):
		t.Fatalf("等待%s超时", what)
	}
}

// sessTestClosedBy 报告会话在 Fake 中的每次打开都以 session/close 关闭。
func sessTestClosedBy(log *fakeacp.Log, sessionID string) bool {
	spans := log.Spans(sessionID)
	for _, s := range spans {
		if !s.Closed || s.Close.Method != MethodSessionClose {
			return false
		}
	}
	return len(spans) > 0
}

// sessTestRaw 构造一条原样发送的 session/update 通知行（用于 Fault.RawLinesBefore）。
func sessTestRaw(sessionID, update string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":%s}}`, sessionID, update)
}

// 覆盖：需求 10.2、10.4（Prompt_Acknowledgement 只认表明受理的更新：写出 prompt 之后才到达的、session/load 尾随的
// config_option_update、available_commands_update 与 context_usage，以及 focus_update 都不算受理，尽管它们已属于这个
// Turn 并交给了回调；期限内没有受理时 Prompt 返回尚未受理的 Turn 并继续跟踪，之后的回复片段才算受理）
func TestSessionPromptAckIgnoresTrailingStateUpdates(t *testing.T) {
	const sid = "sess_ack-1"
	trailing := []string{
		sessTestRaw(sid, `{"sessionUpdate":"config_option_update","configOptions":[{"id":"autopilot","name":"Autopilot","currentValue":"on","options":[{"value":"on","name":"Autopilot"},{"value":"off","name":"Supervised"}]}]}`),
		sessTestRaw(sid, `{"sessionUpdate":"available_commands_update","availableCommands":[]}`),
		sessTestRaw(sid, `{"sessionUpdate":"session_info_update","_meta":{"kiro":{"kind":"context_usage","usagePercentage":0.72}}}`),
	}
	r := sessTestNewRig(t, &fakeacp.Scenario{
		Quiet:    true,
		Sessions: []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/ack", Title: "受理判定"}},
		Load:     fakeacp.LoadSpec{TrailingConfigUpdate: true},
		// 这几行在 Fake 收到 prompt 之后、处理它之前写出，即一定在写出 prompt 之后到达。
		Faults: []fakeacp.Fault{{Method: MethodSessionPrompt, SessionID: sid, Times: 1, RawLinesBefore: trailing}},
		Prompt: fakeacp.PromptSpec{Default: &fakeacp.TurnSpec{Ack: fakeacp.AckNone, NoLeadingConfigUpdate: true,
			Steps: []fakeacp.Step{{Type: fakeacp.StepGate, Name: "ack-go"}, {Type: fakeacp.StepMessage, Text: "好的"}}}},
	})
	cwd := r.cwdOf(sid)
	ctx, cancel := context.WithTimeout(r.ctx, 300*time.Millisecond)
	turn, err := r.m.Prompt(ctx, PromptParams{SessionID: sid, Cwd: cwd, Prompt: []ContentBlock{TextBlock("你好")}})
	cancel()
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	if turn.RunID() == "" || turn.SessionID() != sid {
		t.Fatalf("Turn 的 Run_ID 或会话不对：%q、%q", turn.RunID(), turn.SessionID())
	}
	r.rec.wait(t, "写出 prompt 之后到达的状态更新", func(events []sessTestEvent) bool {
		got := map[string]bool{}
		for _, e := range sessTestOf(events, sessTestUpdate, sid) {
			if e.update.RunID == turn.RunID() {
				got[sessTestKindOf(e.update.Update)] = true
			}
		}
		return got[UpdateConfigOption] && got[UpdateAvailableCommands] &&
			got[UpdateSessionInfo+"/"+InfoContextUsage] && got[UpdateSessionInfo+"/"+InfoFocusUpdate]
	})
	if turn.IsAcked() {
		t.Fatal("尾随的状态更新与 focus_update 不应算作 Prompt_Acknowledgement")
	}
	if _, ended := turn.Record(); ended {
		t.Fatal("Turn 不应已结束")
	}
	if active, ok := r.m.ActiveTurn(sid); !ok || active != turn {
		t.Fatal("期限内没有受理时应继续跟踪该 Turn")
	}

	r.world.OpenGate("ack-go")
	sessTestWaitClosed(t, turn.Acked(), "回复片段带来的受理")
	rec, err := turn.Wait(r.ctx)
	if err != nil || rec.Status != TurnCompleted || rec.Reply != "好的" || !rec.Acked || rec.Refused {
		t.Fatalf("终态记录 = %+v, %v", rec, err)
	}
}

// 覆盖：需求 9.4、10.5（prompt 在受理之前返回 SessionHeldElsewhereError：Prompt 返回分类后的错误，提示含持有方的
// clientInfo 名称、不含 pid；该 Turn 记为 Refused，不调用 TurnEnded；计数归零，Prompt 返回时会话已 session/close）
func TestSessionPromptHeldElsewhereRefused(t *testing.T) {
	const sid = "sess_held-1"
	r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true, Sessions: []fakeacp.SessionSpec{{
		SessionID: sid, Cwd: "/workspace/held", Title: "被占用", HeldBy: &fakeacp.HolderSpec{Name: "Kiro IDE", PID: 4321},
	}}})
	turn, err := r.prompt(sid, r.cwdOf(sid), "继续")
	var held *SessionHeldElsewhereError
	if turn != nil || !errors.As(err, &held) {
		t.Fatalf("Prompt = %v, %v，应返回 *SessionHeldElsewhereError", turn, err)
	}
	if held.Holder != "Kiro IDE" || !strings.Contains(err.Error(), "Kiro IDE") || strings.Contains(err.Error(), "4321") {
		t.Errorf("错误提示应含持有方名称、不含 pid：%q", err.Error())
	}
	if r.m.IsOpen(sid) || r.m.Usage(sid) != 0 {
		t.Errorf("被拒之后会话应已关闭：open=%v usage=%d", r.m.IsOpen(sid), r.m.Usage(sid))
	}
	if !sessTestClosedBy(r.world.Log(), sid) || len(r.world.OpenSessions()) != 0 {
		t.Errorf("Fake 中的会话应以 session/close 关闭：%+v", r.world.Log().Spans(sid))
	}
	latest, ok := r.m.LatestTurn(sid)
	if !ok {
		t.Fatal("被拒的 Turn 也应保留记录")
	}
	if rec, ended := latest.Record(); !ended || !rec.Refused || rec.Acked || rec.Status != TurnFailed ||
		rec.ErrorKind != ErrorKindSessionHeldElsewhere || rec.Reason != held.Error() {
		t.Errorf("终态记录 = %+v", rec)
	}
	if n := len(sessTestOf(r.rec.snapshot(), sessTestTurnEnded, sid)); n != 0 {
		t.Errorf("被拒的 prompt 的错误已由 Prompt 返回，不应再调用 TurnEnded（调用了 %d 次）", n)
	}
}

// 覆盖：需求 14.2（turn_end 与 turn_completion 只是进度，Turn 在 prompt 的响应到达时才结束）、需求 13.3、14.3（回复正文
// 与终态记录不含 agent_thought_chunk）、需求 13.10（TurnEnded 的记录与 Wait 返回的相同，排在该 Turn 的全部实时更新之后）、
// 需求 10.8、10.9（会话已有 Active_Turn 时 Prompt 返回 ErrSessionBusy，不写出新的 session/prompt）
func TestSessionTurnEndsOnlyOnPromptResponse(t *testing.T) {
	const sid = "sess_end-1"
	r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true,
		Sessions: []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/end", Title: "结束判定"}},
		Prompt: fakeacp.PromptSpec{Default: &fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepThought, Text: "先想一想"},
			{Type: fakeacp.StepMessage, Text: "答案是 42"},
			{Type: fakeacp.StepRaw, Update: json.RawMessage(`{"sessionUpdate":"session_info_update","_meta":{"kiro":{"kind":"turn_completion","status":"success"}}}`)},
			{Type: fakeacp.StepRaw, Update: json.RawMessage(`{"sessionUpdate":"session_info_update","_meta":{"kiro":{"kind":"turn_end","stopReason":"end_turn","boundarySource":"observed"}}}`)},
			{Type: fakeacp.StepGate, Name: "respond"},
		}}},
	})
	cwd := r.cwdOf(sid)
	turn, err := r.prompt(sid, cwd, "问题")
	if err != nil || !turn.IsAcked() {
		t.Fatalf("Prompt = %v, %v", turn, err)
	}
	r.rec.wait(t, "提前到达的 turn_end", func(events []sessTestEvent) bool {
		for _, e := range sessTestOf(events, sessTestUpdate, sid) {
			if e.update.RunID == turn.RunID() && sessTestKindOf(e.update.Update) == UpdateSessionInfo+"/"+InfoTurnEnd {
				return true
			}
		}
		return false
	})
	if _, ended := turn.Record(); ended || sessChanClosed(turn.Done()) {
		t.Fatal("prompt 的响应到达之前 Turn 不应结束")
	}
	if active, ok := r.m.ActiveTurn(sid); !ok || active != turn {
		t.Fatal("prompt 的响应到达之前 Turn 仍是 Active_Turn")
	}
	if snap := turn.Snapshot(); snap.Reply != "答案是 42" || snap.Ended {
		t.Errorf("快照 = %+v", snap)
	}
	if _, err := r.prompt(sid, cwd, "再问一次"); !errors.Is(err, ErrSessionBusy) {
		t.Errorf("会话已有 Active_Turn 时应返回 ErrSessionBusy：%v", err)
	}
	if n := len(r.world.Log().Calls(MethodSessionPrompt)); n != 1 {
		t.Errorf("忙会话不应写出新的 session/prompt，Fake 收到 %d 个", n)
	}

	r.world.OpenGate("respond")
	rec, err := turn.Wait(r.ctx)
	if err != nil || rec.Status != TurnCompleted || rec.StopReason != StopReasonEndTurn || rec.Reply != "答案是 42" ||
		!rec.Acked || rec.Refused || rec.Err != nil {
		t.Fatalf("终态记录 = %+v, %v", rec, err)
	}
	if _, ok := r.m.ActiveTurn(sid); ok {
		t.Error("Turn 结束后不应再有 Active_Turn")
	}
	events := r.rec.snapshot()
	endAt := -1
	for i, e := range events {
		switch {
		case e.kind == sessTestTurnEnded && e.session == sid:
			if endAt >= 0 || !reflect.DeepEqual(e.record, rec) {
				t.Errorf("TurnEnded 应恰好调用一次，记录与 Wait 的结果相同：%+v", e.record)
			}
			endAt = i
		case e.kind == sessTestUpdate && e.update.RunID == turn.RunID():
			if endAt >= 0 {
				t.Errorf("TurnEnded 之后不应再有该 Turn 的实时更新：%s", sessTestKindOf(e.update.Update))
			}
			switch e.update.Update.SessionUpdate {
			case UpdateAgentThoughtChunk:
				if e.update.Reply != "" {
					t.Errorf("思考片段不应进入回复正文：%q", e.update.Reply)
				}
			case UpdateAgentMessageChunk:
				if e.update.Reply != "答案是 42" {
					t.Errorf("回复片段之后的正文 = %q", e.update.Reply)
				}
			}
		}
	}
	if endAt < 0 {
		t.Fatal("没有调用 TurnEnded")
	}
}

// 覆盖：需求 17.4（用户消息 ID 与 turn_start 的 turnId、timestamp 在读取 goroutine 中随更新同步记入 Turn 的快照：Update
// 回调全部阻塞、快照中已有回复时三者都已记下，KiroStartedAt 与 Kiro 发出的 turn_start 的 timestamp 相同，供历史流生成
// 与之后回放一致的 OrderKey）
func TestSessionSnapshotRecordsTurnStartWithoutHooks(t *testing.T) {
	const sid = "sess_turn-start"
	r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true,
		Sessions: []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/start", Title: "开始时间"}},
		Prompt: fakeacp.PromptSpec{Default: &fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepMessage, Text: "收到"},
			{Type: fakeacp.StepGate, Name: "respond"},
		}}},
	})
	gate := make(chan struct{})
	r.rec.block(sid, gate)
	released := false
	defer func() {
		if !released {
			close(gate)
		}
	}()
	turn, err := r.prompt(sid, r.cwdOf(sid), "现在开始")
	if err != nil || !turn.IsAcked() {
		t.Fatalf("Prompt = %v, %v（受理不依赖回调）", turn, err)
	}
	sessTestEventually(t, "回复并入快照", func() bool { return turn.Snapshot().Reply == "收到" })
	snap := turn.Snapshot()
	if n := len(sessTestOf(r.rec.snapshot(), sessTestUpdate, sid)); n != 0 {
		t.Fatalf("Update 回调阻塞期间不应送达更新（已送达 %d 条）", n)
	}
	var start SessionUpdate
	for _, rec := range r.world.Log().NotificationsOut("session/update") {
		if rec.SessionID != sid || rec.UpdateKind() != UpdateSessionInfo+"/"+InfoTurnStart {
			continue
		}
		var p struct {
			Update SessionUpdate `json:"update"`
		}
		if err := json.Unmarshal(rec.Params, &p); err != nil {
			t.Fatalf("解码 Fake 发出的 turn_start 失败：%v", err)
		}
		start = p.Update
	}
	want, err := time.Parse(time.RFC3339Nano, start.Meta.Kiro.Timestamp)
	if err != nil || start.Meta.Kiro.TurnID == "" {
		t.Fatalf("Fake 应发出带 turnId 与可解析 timestamp 的 turn_start：%+v", start.Meta.Kiro)
	}
	if !snap.KiroStartedAt.Equal(want) || snap.KiroTurnID != start.Meta.Kiro.TurnID || snap.UserMessageID == "" {
		t.Errorf("回调阻塞时快照应已记下 turn_start 与用户消息 ID：KiroStartedAt=%v（应为 %v）、KiroTurnID=%q（应为 %q）、UserMessageID=%q",
			snap.KiroStartedAt, want, snap.KiroTurnID, start.Meta.Kiro.TurnID, snap.UserMessageID)
	}

	close(gate)
	released = true
	r.world.OpenGate("respond")
	if rec, err := turn.Wait(r.ctx); err != nil || rec.Status != TurnCompleted || rec.Reply != "收到" {
		t.Fatalf("终态记录 = %+v, %v", rec, err)
	}
}

// 覆盖：需求 9.6、16.8、16.9（Turn 结束时仍待处理的审批：先调用 TurnEnded，再以 cancelled 回复该审批并调用 ApprovalSettled，
// 最后释放计数并 session/close；Done 关闭时会话已关闭）
func TestSessionTurnEndSequence(t *testing.T) {
	const sid = "sess_seq-1"
	r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true,
		Sessions: []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/seq", Title: "收尾顺序", Autopilot: "off"}},
		Prompt: fakeacp.PromptSpec{Default: &fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepTool, Title: "写入文件", Command: "echo hi > a.txt"},
		}}},
	})
	turn, err := r.prompt(sid, r.cwdOf(sid), "写文件")
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	events := r.rec.wait(t, "审批请求", func(events []sessTestEvent) bool { return len(sessTestOf(events, sessTestApproval, sid)) == 1 })
	approval := sessTestOf(events, sessTestApproval, sid)[0].approval
	// 绕过 Interrupt 直接取消：Turn 以 cancelled 结束时审批仍待处理。
	if err := r.client.Cancel(r.ctx, sid); err != nil {
		t.Fatalf("Cancel 失败：%v", err)
	}
	rec, err := turn.Wait(r.ctx)
	if err != nil || rec.Status != TurnInterrupted || rec.StopReason != StopReasonCancelled {
		t.Fatalf("终态记录 = %+v, %v", rec, err)
	}

	log := r.world.Log()
	if !sessTestClosedBy(log, sid) || r.m.IsOpen(sid) {
		t.Fatalf("Done 关闭时会话应已关闭：%+v", log.Spans(sid))
	}
	replies := log.PermissionReplies()
	if len(replies) != 1 || !strings.Contains(string(replies[0].Result), `"cancelled"`) {
		t.Fatalf("应以 cancelled 回复仍待处理的审批一次：%+v", replies)
	}
	closes := sessTestCallsFor(log, MethodSessionClose, sid)
	if len(closes) != 1 || closes[0].Seq < replies[0].Seq {
		t.Errorf("session/close 应在回复审批之后：回复 #%d，关闭 %+v", replies[0].Seq, closes)
	}
	var kinds []string
	var settled ApprovalSettlement
	for _, e := range r.rec.snapshot() {
		if e.session != sid || e.kind == sessTestUpdate || e.kind == sessTestCatalog {
			continue
		}
		kinds = append(kinds, e.kind)
		if e.kind == sessTestSettled {
			settled = e.settled
		}
	}
	if want := []string{sessTestApproval, sessTestTurnEnded, sessTestSettled}; !slices.Equal(kinds, want) {
		t.Errorf("回调顺序 = %v，应为 %v", kinds, want)
	}
	if settled.RequestID != approval.RequestID || settled.Reason != SettleTurnEnded || settled.Outcome != CancelledOutcome() {
		t.Errorf("审批收敛 = %+v", settled)
	}
	if n := len(r.m.PendingApprovals(sid)); n != 0 {
		t.Errorf("收敛之后不应再有待处理的审批：%d", n)
	}
}

// 覆盖：需求 14.8、14.9（结束不超过 30 分钟的 Turn 可按 Run_ID 或该会话最近一次 Turn 取得已记录的终态；超过 30 分钟后
// 不再保留）、需求 4.11（终态记录不随会话关闭而丢失）
func TestSessionTurnRecordRetention(t *testing.T) {
	const sid = "sess_keep-1"
	clock := &sessTestClock{now: time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)}
	r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true, Sessions: []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/keep", Title: "保留"}}},
		func(c *SessionManagerConfig) { c.Now = clock.Now })
	turn, err := r.prompt(sid, r.cwdOf(sid), "你好")
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	rec, err := turn.Wait(r.ctx)
	if err != nil || rec.Status != TurnCompleted || !rec.EndedAt.Equal(clock.Now()) || !rec.StartedAt.Equal(clock.Now()) {
		t.Fatalf("终态记录 = %+v, %v", rec, err)
	}
	if r.m.IsOpen(sid) {
		t.Fatal("Turn 结束后会话应已关闭")
	}
	check := func(when string, want bool) {
		t.Helper()
		if got, ok := r.m.Turn(turn.RunID()); ok != want || (ok && got != turn) {
			t.Errorf("%s：按 Run_ID 取得 = %v，应为 %v", when, ok, want)
		}
		if got, ok := r.m.LatestTurn(sid); ok != want || (ok && got != turn) {
			t.Errorf("%s：取得最近一次 Turn = %v，应为 %v", when, ok, want)
		}
	}
	check("刚结束", true)
	clock.Advance(DefaultTurnRetention)
	check("结束 30 分钟", true)
	clock.Advance(time.Millisecond)
	check("结束超过 30 分钟", false)
}

// 覆盖：需求 13.5（session/load 返回之前收到的更新与带 replay 标记的更新——包括响应之后仍在途的回放——只记入正文，不交给
// Update）、需求 17.11（Synthetic_Closure 单独标注，真实的 turn_end 不标注）、需求 11.7（正文中的图片删去 base64 数据）、
// 需求 13.11（加载后目录或当前选择与加载前不同时调用 CatalogChanged：首次加载与其他客户端改了模式之后各一次，没有变化的
// 加载不调用）、需求 9.3（session/load 传入 session/list 记录的 cwd 与 replayLimit）
func TestSessionReplayNotLiveAndSyntheticClosure(t *testing.T) {
	const sid = "sess_replay-1"
	r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true,
		Sessions: []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/replay", Title: "回放",
			Turns: []fakeacp.TurnSpec{{User: &fakeacp.UserSpec{Text: "第一轮", Images: []fakeacp.ImageSpec{{}}},
				Steps: []fakeacp.Step{{Type: fakeacp.StepTool, Command: "ls"}, {Type: fakeacp.StepMessage, Text: "完成"}}}},
			// 其他客户端正在进行的 Turn：回放末尾带合成的工具失败结果与 turn_end。
			RunningTurn: &fakeacp.TurnSpec{User: &fakeacp.UserSpec{Text: "进行中"}, Steps: []fakeacp.Step{{Type: fakeacp.StepTool, Command: "sleep 100"}}},
		}},
		Load: fakeacp.LoadSpec{NoTrailing: true, ReplayAfterResponse: 2},
	})
	cwd := r.cwdOf(sid)
	// barrier 经 set_config_option 产生第 n 条实时的 config_option_update（回放的不会送达）：同一会话的分发按顺序，
	// 它送达时，之前排进队列的事件都已送达。
	barrier := func(n int) {
		t.Helper()
		if err := r.client.SetConfigOption(r.ctx, sid, ConfigIDAutopilot, "on"); err != nil {
			t.Fatalf("SetConfigOption 失败：%v", err)
		}
		updates := r.updatesMatching(sid, n, "实时的 config_option_update", sessTestConfigUpdate(ConfigIDAutopilot, "on"))
		if u := updates[n-1]; u.CatalogChanged || u.RunID != "" {
			t.Errorf("取值不变的 config_option_update 不应改变目录，也不属于任何 Turn：%+v", u)
		}
	}

	lease, err := r.m.Acquire(r.ctx, sid, cwd)
	if err != nil {
		t.Fatalf("Acquire 失败：%v", err)
	}
	var tr Transcript
	sessTestEventually(t, "在途的回放记入正文", func() bool {
		tr, _ = r.m.Transcript(sid)
		n := len(tr.Entries)
		return n > 0 && sessTestKindOf(tr.Entries[n-1].Update) == UpdateSessionInfo+"/"+InfoSessionUsage
	})
	barrier(1)
	if updates := sessTestOf(r.rec.snapshot(), sessTestUpdate, sid); len(updates) != 1 {
		t.Fatalf("回放不应交给 Update，只应收到 barrier 的那一条：%s", sessTestDescribe(updates))
	}
	if now, _ := r.m.Transcript(sid); len(now.Entries) != len(tr.Entries)+1 || now.Entries[len(tr.Entries)].Replay ||
		now.Entries[len(tr.Entries)].Update.SessionUpdate != UpdateConfigOption {
		t.Errorf("实时更新应排在回放之后记入正文：%d 条 → %d 条", len(tr.Entries), len(now.Entries))
	}
	if tr.OpenedVia != MethodSessionLoad || tr.ReplayWindow != nil {
		t.Errorf("正文来源 = %q，replayWindow = %+v", tr.OpenedVia, tr.ReplayWindow)
	}
	var synthetic, observedEnds, images int
	for _, e := range tr.Entries {
		if !e.Replay || e.RunID != "" || e.Prompt {
			t.Errorf("加载得到的条目都应是回放：%+v", e)
		}
		u := e.Update
		isSynth := u.Meta.Kiro.BoundarySource == BoundaryRecovered || strings.HasSuffix(u.Meta.Kiro.MessageID, "-synthetic")
		if e.SyntheticClosure != isSynth {
			t.Errorf("Synthetic_Closure 标注错误：%s %+v", sessTestKindOf(u), u.Meta.Kiro)
		}
		if e.SyntheticClosure {
			synthetic++
		}
		if u.InfoKind() == InfoTurnEnd && u.Meta.Kiro.BoundarySource == BoundaryObserved && !e.SyntheticClosure {
			observedEnds++
		}
		if u.Content != nil && u.Content.Type == ContentTypeImage {
			images++
			if u.Content.Data != "" || u.Content.MimeType != "image/png" {
				t.Errorf("正文中的图片应删去 base64 数据：%+v", u.Content)
			}
		}
	}
	if synthetic != 2 || observedEnds != 1 || images != 1 {
		t.Errorf("合成收尾 %d 条（应为 2）、真实的 turn_end %d 条（应为 1）、图片 %d 条（应为 1）", synthetic, observedEnds, images)
	}
	var load struct {
		Cwd  string `json:"cwd"`
		Meta struct {
			Kiro struct {
				ReplayLimit int `json:"replayLimit"`
			} `json:"kiro"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(r.world.Log().Calls(MethodSessionLoad)[0].Params, &load)
	if load.Cwd != cwd || load.Meta.Kiro.ReplayLimit != DefaultReplayLimit {
		t.Errorf("session/load 参数 = %+v", load)
	}
	catalogs := sessTestOf(r.rec.snapshot(), sessTestCatalog, sid)
	if len(catalogs) != 1 || catalogs[0].catalog.Catalog.CurrentMode != "vibe" {
		t.Fatalf("首次加载应调用一次 CatalogChanged：%+v", catalogs)
	}
	lease.Release()
	if _, ok := r.m.Transcript(sid); ok || r.m.IsOpen(sid) {
		t.Fatal("会话关闭后不应再有缓存的正文")
	}

	// 目录与当前选择都没有变化：不调用 CatalogChanged。
	lease, err = r.m.Acquire(r.ctx, sid, cwd)
	if err != nil {
		t.Fatalf("Acquire 失败：%v", err)
	}
	barrier(2)
	if n := len(sessTestOf(r.rec.snapshot(), sessTestCatalog, sid)); n != 1 {
		t.Errorf("没有变化的加载不应调用 CatalogChanged（共 %d 次）", n)
	}
	lease.Release()

	// 其他客户端把模式改为 spec：下一次加载调用 CatalogChanged。
	other := &sessTestProvider{world: r.world, log: redact.NewLogger(io.Discard, redact.New())}
	defer other.close()
	oc := NewACPClient(other, ClientOptions{Logger: other.log})
	if _, err := oc.SessionLoad(r.ctx, LoadSessionParams{SessionID: sid, Cwd: cwd}); err != nil {
		t.Fatalf("其他客户端加载失败：%v", err)
	}
	if err := oc.SetMode(r.ctx, sid, "spec"); err != nil {
		t.Fatalf("其他客户端切换模式失败：%v", err)
	}
	if err := oc.SessionClose(r.ctx, sid); err != nil {
		t.Fatalf("其他客户端关闭会话失败：%v", err)
	}
	lease, err = r.m.Acquire(r.ctx, sid, cwd)
	if err != nil {
		t.Fatalf("Acquire 失败：%v", err)
	}
	events := r.rec.wait(t, "模式变化后的 CatalogChanged", func(events []sessTestEvent) bool {
		return len(sessTestOf(events, sessTestCatalog, sid)) == 2
	})
	if c := sessTestOf(events, sessTestCatalog, sid)[1].catalog.Catalog; c.CurrentMode != "spec" {
		t.Errorf("CatalogChanged 的当前模式 = %q，应为 spec", c.CurrentMode)
	}
	lease.Release()
	if len(r.world.OpenSessions()) != 0 || r.m.IsOpen(sid) {
		t.Errorf("读完之后不应有打开的会话：%v", r.world.OpenSessions())
	}
}

// 覆盖：需求 13.4（config_option_update 与 current_mode_update 更新 Option_Catalog 与当前选择，LiveUpdate.CatalogChanged
// 说明是否改变）、需求 18.2、18.3、18.15（目录含 model、effortLevel 与 autopilot 配置项及当前值，没有公布时为 nil；会话
// 关闭后目录与当前值仍保留）、需求 12.1、12.2（尚无任何目录时 LatestCatalog 为空，之后保留最近一次目录供草稿使用）
func TestSessionOptionCatalogUpdates(t *testing.T) {
	t.Run("3.7.0 的默认目录", func(t *testing.T) {
		r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true, Catalog: fakeacp.CatalogSpec{CurrentModeUpdate: true}})
		if _, ok := r.m.LatestCatalog(); ok {
			t.Fatal("还没有任何会话时不应有目录")
		}
		cfg, lease, err := r.m.NewSession(r.ctx, NewSessionParams{Cwd: "/workspace/catalog"})
		if err != nil {
			t.Fatalf("NewSession 失败：%v", err)
		}
		sid := cfg.SessionID
		if !r.m.IsOpen(sid) || r.m.Usage(sid) != 1 {
			t.Fatalf("新会话的计数应从 session/new 开始：open=%v usage=%d", r.m.IsOpen(sid), r.m.Usage(sid))
		}
		cat, ok := r.m.Catalog(sid)
		var modes []string
		for _, md := range cat.Modes {
			modes = append(modes, md.ID)
		}
		if want := []string{"vibe", "spec", "quick-spec", "bug-fix", "plan", "autonomous", "semantic_reviewer"}; !ok || !slices.Equal(modes, want) ||
			cat.CurrentMode != "vibe" || !cat.HasMode("quick-spec") || cat.HasMode("agent") {
			t.Fatalf("模式目录 = %v（当前 %q），应为 %v（当前 vibe）", modes, cat.CurrentMode, want)
		}
		if cat.Model == nil || cat.Model.CurrentValue != "auto" || len(cat.Model.Options) != 8 {
			t.Errorf("模型配置项 = %+v", cat.Model)
		}
		if cat.Autopilot == nil || cat.Autopilot.CurrentValue != "on" || len(cat.Autopilot.Options) != 2 || cat.EffortLevel != nil {
			t.Errorf("autopilot = %+v，effortLevel = %+v（3.7.0 没有 effortLevel）", cat.Autopilot, cat.EffortLevel)
		}
		if latest, ok := r.m.LatestCatalog(); !ok || !reflect.DeepEqual(latest, cat) {
			t.Errorf("最近一次目录 = %+v", latest)
		}

		sonnet := sessTestConfigUpdate(ConfigIDModel, "claude-sonnet-4.5")
		if err := r.client.SetConfigOption(r.ctx, sid, ConfigIDModel, "claude-sonnet-4.5"); err != nil {
			t.Fatalf("SetConfigOption 失败：%v", err)
		}
		u := r.updatesMatching(sid, 1, "模型变化", sonnet)[0]
		if cat, _ = r.m.Catalog(sid); !u.CatalogChanged || cat.Model.CurrentValue != "claude-sonnet-4.5" {
			t.Errorf("config_option_update 应更新当前模型：changed=%v model=%q", u.CatalogChanged, cat.Model.CurrentValue)
		}
		// 取值不变的 set_config_option 同样推送完整列表（内容与上一条相同），按顺序是第二条。
		if err := r.client.SetConfigOption(r.ctx, sid, ConfigIDAutopilot, "on"); err != nil {
			t.Fatalf("SetConfigOption 失败：%v", err)
		}
		if u := r.updatesMatching(sid, 2, "取值不变的更新", sonnet)[1]; u.CatalogChanged {
			t.Error("取值不变的 config_option_update 不应报告目录变化")
		}
		if err := r.client.SetMode(r.ctx, sid, "quick-spec"); err != nil {
			t.Fatalf("SetMode 失败：%v", err)
		}
		r.updatesMatching(sid, 1, "current_mode_update", sessTestModeUpdate("quick-spec"))
		if cat, _ = r.m.Catalog(sid); cat.CurrentMode != "quick-spec" {
			t.Errorf("切换模式之后当前模式 = %q", cat.CurrentMode)
		}

		lease.Release()
		if r.m.IsOpen(sid) {
			t.Fatal("计数归零后会话应已关闭")
		}
		if cat, ok := r.m.Catalog(sid); !ok || cat.CurrentMode != "quick-spec" || cat.Model.CurrentValue != "claude-sonnet-4.5" {
			t.Errorf("会话关闭后目录与当前值仍应保留：%+v", cat)
		}
		if latest, _ := r.m.LatestCatalog(); latest.CurrentMode != "quick-spec" {
			t.Errorf("最近一次目录应来自最近的更新：%q", latest.CurrentMode)
		}
	})

	t.Run("推理强度与只在 modes 中的模式", func(t *testing.T) {
		r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true, Catalog: fakeacp.CatalogSpec{
			EffortLevel: true, DefaultModel: "claude-sonnet-4.5", NoModeConfigOption: true, DefaultMode: "spec",
			NoAutopilot: true, CurrentModeUpdate: true,
		}})
		cfg, lease, err := r.m.NewSession(r.ctx, NewSessionParams{Cwd: "/workspace/effort"})
		if err != nil {
			t.Fatalf("NewSession 失败：%v", err)
		}
		defer lease.Release()
		sid := cfg.SessionID
		cat, _ := r.m.Catalog(sid)
		var levels []string
		if cat.EffortLevel != nil {
			for _, o := range cat.EffortLevel.Options {
				levels = append(levels, o.Value)
			}
		}
		if cat.EffortLevel == nil || cat.EffortLevel.CurrentValue != "medium" || !slices.Equal(levels, []string{"low", "medium", "high"}) {
			t.Errorf("推理强度配置项 = %+v", cat.EffortLevel)
		}
		if len(cat.Modes) != 7 || cat.CurrentMode != "spec" || cat.Autopilot != nil {
			t.Errorf("没有 mode 配置项时模式取自 modes：%d 个，当前 %q；autopilot = %+v", len(cat.Modes), cat.CurrentMode, cat.Autopilot)
		}
		if err := r.client.SetMode(r.ctx, sid, "plan"); err != nil {
			t.Fatalf("SetMode 失败：%v", err)
		}
		u := r.updatesMatching(sid, 1, "current_mode_update", sessTestModeUpdate("plan"))[0]
		if cat, _ = r.m.Catalog(sid); !u.CatalogChanged || cat.CurrentMode != "plan" {
			t.Errorf("current_mode_update 应更新当前模式：changed=%v mode=%q", u.CatalogChanged, cat.CurrentMode)
		}
	})
}

// 覆盖：需求 5.8（按 toolCallId 关联 tool_call、tool_call_update 与 Approval_Request：审批带 agent 写的工具标题，工具调用
// 带审批中的命令文本）、需求 16.1、16.2、16.3（审批登记为待处理，动作只来自请求的选项）、需求 16.4、16.7、16.8
// （ResolveApproval：无效的选项与已处理的审批返回错误且不回复，有效的选项只回复一次）
func TestSessionToolCallCorrelation(t *testing.T) {
	const sid = "sess_tool-1"
	r := sessTestNewRig(t, &fakeacp.Scenario{Quiet: true,
		Sessions: []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/tool", Title: "工具", Autopilot: "off"}},
		Prompt: fakeacp.PromptSpec{Default: &fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepTool, Title: "写入文件", Command: "echo hi > a.txt", Output: "done"},
			{Type: fakeacp.StepMessage, Text: "已写入"},
		}}},
	})
	turn, err := r.prompt(sid, r.cwdOf(sid), "写文件")
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	events := r.rec.wait(t, "审批请求", func(events []sessTestEvent) bool { return len(sessTestOf(events, sessTestApproval, sid)) == 1 })
	a := sessTestOf(events, sessTestApproval, sid)[0].approval
	var options []string
	for _, o := range a.Options {
		options = append(options, o.OptionID)
	}
	if a.RunID != turn.RunID() || a.ToolTitle != "写入文件" || a.ToolKind != "execute" || a.ToolCall.Title != "echo hi > a.txt" ||
		a.Command != "echo hi > a.txt" || !slices.Equal(options, []string{"accept", "always-accept", "reject", "always-reject"}) {
		t.Fatalf("审批 = %+v", a)
	}
	if pending := r.m.PendingApprovals(sid); len(pending) != 1 || pending[0].RequestID != a.RequestID {
		t.Fatalf("待处理的审批 = %+v", pending)
	}
	if got, ok := r.m.PendingApproval(a.RequestID); !ok || got.ToolTitle != "写入文件" {
		t.Fatalf("PendingApproval = %+v, %v", got, ok)
	}

	if err := r.m.ResolveApproval(r.ctx, a.RequestID, "allow"); !errors.Is(err, ErrApprovalOptionInvalid) {
		t.Errorf("不是请求提供的选项时应返回 ErrApprovalOptionInvalid：%v", err)
	}
	if err := r.m.ResolveApproval(r.ctx, "perm-unknown", "accept"); !errors.Is(err, ErrApprovalNotPending) {
		t.Errorf("不存在的审批应返回 ErrApprovalNotPending：%v", err)
	}
	if n := len(r.world.Log().PermissionReplies()); n != 0 {
		t.Fatalf("无效的回复不应写出，Fake 收到 %d 个回复", n)
	}
	if err := r.m.ResolveApproval(r.ctx, a.RequestID, "accept"); err != nil {
		t.Fatalf("ResolveApproval 失败：%v", err)
	}
	if err := r.m.ResolveApproval(r.ctx, a.RequestID, "accept"); !errors.Is(err, ErrApprovalNotPending) {
		t.Errorf("同一审批只能回复一次：%v", err)
	}
	rec, err := turn.Wait(r.ctx)
	if err != nil || rec.Status != TurnCompleted || rec.Reply != "已写入" {
		t.Fatalf("终态记录 = %+v, %v", rec, err)
	}

	snap := turn.Snapshot()
	if len(snap.Tools) != 1 {
		t.Fatalf("工具调用 = %+v", snap.Tools)
	}
	tc := snap.Tools[0]
	if tc.ToolCallID != a.ToolCall.ToolCallID || tc.Title != "写入文件" || tc.Kind != "execute" || tc.Status != "completed" ||
		tc.Command != "echo hi > a.txt" || tc.ApprovalRequestID != a.RequestID || len(tc.Content) == 0 {
		t.Errorf("按 toolCallId 合并的工具调用 = %+v", tc)
	}
	var last *ToolCallState
	for _, e := range sessTestOf(r.rec.snapshot(), sessTestUpdate, sid) {
		if e.update.Tool != nil {
			if e.update.Tool.ToolCallID != a.ToolCall.ToolCallID {
				t.Errorf("工具调用更新的 toolCallId = %q", e.update.Tool.ToolCallID)
			}
			last = e.update.Tool
		}
	}
	if last == nil || last.Status != "completed" || last.Command != "echo hi > a.txt" {
		t.Errorf("最后一条工具调用更新 = %+v", last)
	}
	replies := r.world.Log().PermissionReplies()
	if len(replies) != 1 || !strings.Contains(string(replies[0].Result), `"accept"`) || strings.Contains(string(replies[0].Result), "consent") {
		t.Errorf("应只以所选选项回复一次，且不附 consent：%+v", replies)
	}
	settled := sessTestOf(r.rec.snapshot(), sessTestSettled, sid)
	if len(settled) != 1 || settled[0].settled.Reason != SettleResolved || settled[0].settled.Outcome != SelectedOutcome("accept") ||
		settled[0].settled.Err != nil {
		t.Errorf("审批收敛 = %+v", settled)
	}
}
