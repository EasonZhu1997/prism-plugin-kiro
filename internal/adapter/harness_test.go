package adapter

// 本文件是适配器测试共用的装置（任务 17.1，原属 17.2）：以进程内的 Fake_ACP_Agent（conformance/fakeacp）为后端构造
// Adapter，组装方式与入口（任务 27.1）相同，只是用测试用的 ConnProvider 代替 kiro.Supervisor、用假 Prober 代替诊断：
//
//	fakeacp.World ──Spawn──▶ 进程内 Fake 实例 ──kiro.NewConn──▶ harnessProvider（自己发 initialize）
//	  ──▶ kiro.NewACPClient ──▶ kiro.NewSessionManager ──▶ New（harnessProber、真实时钟或 ManualClock）
//
// 辅助函数与类型一律以 harness 开头；其他测试文件用自己的前缀（例如 probeTest、sendTest），避免同包重名。用法：
//
//	h := harnessNew(t, harnessSessionScenario("sess_a"))       // 预置一个空闲会话；sc 为 nil 时没有预置会话
//	h := harnessNew(t, sc, harnessManualClock())                // 期限在 h.manual 上计时，h.manual.Advance 推进
//	h := harnessNew(t, sc, harnessConfig(func(c *Config) { c.ResponseDeadline = 300 * time.Millisecond }))
//	hints, err := h.a.ListSessions(h.reqCtx())                  // reqCtx 相当于 bridgeserver 交给方法的请求 context
//	turn := h.prompt("sess_a", "你好")                          // 直接经 SessionManager 发起 Turn（不经 Adapter.Send）
//	rec := h.waitTurn(turn)                                     // 等收尾完成：终态已交给钩子、计数已释放
//	sub := h.subscribe(h.native("sess_a"))                      // 调用 Adapter.Subscribe，在后台收集事件
//	ev := sub.waitFor("终态事件", func(e pluginbridge.PluginEvent) bool { return e.Type == eventRunCompleted })
//	hs := h.readHistory(h.native("sess_a"), pluginbridge.HistoryStreamRequest{StreamID: "s1", Limit: 5})
//	hs.waitFor("历史流结束", harnessHistoryDone)
//	m := h.mark(); ...; reqs := h.requestsSince(m)              // 断言此后没有向 Kiro CLI 发请求
//	h.waitReleased("sess_a")                                    // 等会话在 Fake 中关闭（空闲时不持有占用）
//	log := h.log()                                              // Fake 的记录：Requests、Calls、Spans、OpenSessions……
//
// 默认在构造时启动 Fake 实例（client.Initialized 为 true，advertises 可用）；harnessNotStarted 不启动。测试结束时依次调用
// Adapter.Close、SessionManager.Close 并结束全部 Fake 实例，错误被忽略（骨架阶段 Close 是桩）。不要用 harnessConfig 替换
// Client、Sessions 或 Prober：装置的 h.client、h.sm 与 h.prober 就是交给 Adapter 的对象。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const (
	// harnessTimeout 是装置中单次等待（事件、Fake 记录、条件、Turn 结束）的上限，用真实时间。
	harnessTimeout = 10 * time.Second
	// harnessRequestTimeout 是 reqCtx 的期限，相当于 bridgeserver 交给方法的请求 context（生产为 28 秒）。
	harnessRequestTimeout = 15 * time.Second
	// harnessKiroVersion 是 harnessReadyReport 的 actual_version，与 Fake 默认的 kiro-cli --version 一致。
	harnessKiroVersion = "3.7.0"
)

// ---- 日志 ----

// harnessLogBuf 是并发安全的日志缓冲：装置的 Logger 写入它，测试用 h.logLines 读取插件写的日志。
type harnessLogBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (w *harnessLogBuf) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// lines 返回已写入的日志行；没有日志时返回空切片。
func (w *harnessLogBuf) lines() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	text := strings.TrimRight(w.b.String(), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// ---- 测试用的 ConnProvider 与 Prober ----

// harnessCall 是 kiro.CallObserver 收到的一次调用结果：ACPClient 每次请求结束后以方法名与已分类的错误调用 ObserveCall。
type harnessCall struct {
	Method string
	Err    error
}

// harnessProvider 是测试用的 kiro.ConnProvider 与 kiro.CallObserver，相当于 kiro.Supervisor 的最小替身：在 World 中启动
// Fake 实例并自己发 initialize（protocolVersion 1，clientInfo 为 prism-plugin-kiro 与 PluginVersion）；当前实例退出后，
// 下一次 Conn 启动新实例（会话存储由 World 共享）。close 之后 Conn 返回 *kiro.UnavailableError，与关闭后的 Supervisor 一致。
// Diagnostic 返回假 Prober 当前的诊断，不计入 Probe 的调用次数。
type harnessProvider struct {
	world  *fakeacp.World
	log    *redact.Logger
	prober *harnessProber

	mu       sync.Mutex
	proc     *fakeacp.Process
	conn     *kiro.Conn
	init     kiro.InitializeResult
	all      []*fakeacp.Process
	conns    []*kiro.Conn
	observed []harnessCall
	closed   bool
}

func (p *harnessProvider) Conn(ctx context.Context) (*kiro.Conn, kiro.InitializeResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, kiro.InitializeResult{}, &kiro.UnavailableError{Reason: "插件正在关闭，Kiro CLI 不再可用", Err: kiro.ErrSupervisorClosed}
	}
	if p.conn != nil && p.conn.Err() == nil {
		return p.conn, p.init, nil
	}
	proc := p.world.Spawn("acp", "--agent-engine=v3")
	conn := kiro.NewConn(proc.Stdout, proc.Stdin, kiro.ConnOptions{Logger: p.log})
	go func() { _, _ = io.Copy(io.Discard, proc.Stderr) }()
	p.all = append(p.all, proc)
	p.conns = append(p.conns, conn)
	params := map[string]any{
		"protocolVersion":    kiro.ACPProtocolVersion,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": kiro.ClientInfoName, "version": PluginVersion},
	}
	var init kiro.InitializeResult
	if err := conn.Call(ctx, kiro.MethodInitialize, params, &init); err != nil {
		return nil, kiro.InitializeResult{}, err
	}
	p.proc, p.conn, p.init = proc, conn, init
	return conn, init, nil
}

func (p *harnessProvider) Current() (*kiro.Conn, kiro.InitializeResult, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.conn == nil || p.conn.Err() != nil {
		return nil, kiro.InitializeResult{}, false
	}
	return p.conn, p.init, true
}

func (p *harnessProvider) Diagnostic() pluginbridge.Diagnostic { return p.prober.current().Diagnostic }

func (p *harnessProvider) ObserveCall(method string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.observed = append(p.observed, harnessCall{Method: method, Err: err})
}

// calls 返回 ObserveCall 收到的调用结果（按先后顺序）。
func (p *harnessProvider) calls() []harnessCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.observed)
}

// crash 强制结束当前的 Fake 实例（模拟 kiro-cli 意外退出），等连接关闭后返回。
func (p *harnessProvider) crash(t *testing.T) {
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
	case <-time.After(harnessTimeout):
		t.Fatal("Fake 实例结束后连接没有关闭")
	}
}

// close 关闭全部连接并结束全部 Fake 实例；之后 Conn 不再启动新实例。可以重复调用。
func (p *harnessProvider) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for _, c := range p.conns {
		_ = c.Close()
	}
	for _, proc := range p.all {
		_ = proc.Stdin.Close()
		_ = proc.Kill()
	}
}

// harnessProber 是测试用的 Prober：返回 set 设置的诊断快照（默认 harnessReadyReport），并记录 Probe 的调用次数。
type harnessProber struct {
	mu     sync.Mutex
	report kiro.DiagnosticReport
	calls  int
}

func (p *harnessProber) Probe() kiro.DiagnosticReport {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return harnessCloneReport(p.report)
}

// set 替换之后 Probe 返回的诊断快照。
func (p *harnessProber) set(r kiro.DiagnosticReport) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.report = r
}

// current 返回当前的诊断快照，不计入调用次数。
func (p *harnessProber) current() kiro.DiagnosticReport {
	p.mu.Lock()
	defer p.mu.Unlock()
	return harnessCloneReport(p.report)
}

// count 返回 Probe 的调用次数。
func (p *harnessProber) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// harnessReadyReport 返回 ready 的诊断快照：经 kiro.Diagnose 映射已初始化、能力齐全、最近一次 session/list 成功的状态，
// actual_version 为 harnessKiroVersion。
func harnessReadyReport() kiro.DiagnosticReport {
	return harnessReport(kiro.DiagnosticInput{
		Version:       harnessKiroVersion,
		Phase:         kiro.ProcessInitialized,
		Capabilities:  kiro.RequiredCapabilities{LoadSession: true, SessionList: true, SessionClose: true},
		SessionListOK: true,
	})
}

// harnessReport 返回 kiro.Diagnose 对 in 的映射结果，用来构造未安装、启动中、需要认证等诊断。
func harnessReport(in kiro.DiagnosticInput) kiro.DiagnosticReport {
	return kiro.Diagnose(in, redact.New())
}

func harnessCloneReport(r kiro.DiagnosticReport) kiro.DiagnosticReport {
	r.Diagnostic.Actions = slices.Clone(r.Diagnostic.Actions)
	r.Diagnostic.Facts = maps.Clone(r.Diagnostic.Facts)
	r.Diagnostic.Metadata = maps.Clone(r.Diagnostic.Metadata)
	return r
}

// ---- 装置 ----

// harnessOptions 是 harnessNew 的选项，经 harnessOption 设置。
type harnessOptions struct {
	manual   bool
	noStart  bool
	report   *kiro.DiagnosticReport
	config   []func(*Config)
	smConfig []func(*kiro.SessionManagerConfig)
}

// harnessOption 是 harnessNew 的一个选项。
type harnessOption func(*harnessOptions)

// harnessManualClock 让 Adapter 与 SessionManager 使用 kiro.ManualClock（h.manual）：期限只在 h.manual.Advance 时到达，
// 推进之前先用 h.manual.WaitPending 确认计时器已经建立。
func harnessManualClock() harnessOption { return func(o *harnessOptions) { o.manual = true } }

// harnessNotStarted 不在构造时启动 Fake 实例：client.Initialized 为 false，直到某个调用需要 Kiro CLI。
func harnessNotStarted() harnessOption { return func(o *harnessOptions) { o.noStart = true } }

// harnessProbeReport 设置假 Prober 最初返回的诊断快照（之后可用 h.prober.set 修改）。
func harnessProbeReport(r kiro.DiagnosticReport) harnessOption {
	return func(o *harnessOptions) { o.report = &r }
}

// harnessConfig 在 New 之前修改 Adapter 的 Config，例如缩短期限；可以多次使用，按顺序执行。
func harnessConfig(f func(*Config)) harnessOption {
	return func(o *harnessOptions) { o.config = append(o.config, f) }
}

// harnessSessionConfig 在构造之前修改 SessionManager 的配置，例如 ReplayLimit、TurnRetention、CloseTimeout。
func harnessSessionConfig(f func(*kiro.SessionManagerConfig)) harnessOption {
	return func(o *harnessOptions) { o.smConfig = append(o.smConfig, f) }
}

// harness 是以进程内 Fake_ACP_Agent 为后端的 Adapter 测试装置，见文件开头的用法。
type harness struct {
	t      *testing.T
	ctx    context.Context // 整个测试的生命周期，测试结束时取消
	world  *fakeacp.World
	prov   *harnessProvider
	client *kiro.ACPClient
	sm     *kiro.SessionManager
	prober *harnessProber
	clock  kiro.Clock        // Adapter 与 SessionManager 共用的时钟
	manual *kiro.ManualClock // 使用 harnessManualClock 时非 nil，与 clock 相同
	logs   *harnessLogBuf
	a      *Adapter

	closeCalls atomic.Int32 // Config.CloseProcess 的调用次数
}

// harnessNew 按场景 sc（nil 时为 Fake 的默认场景，没有预置会话）构造装置，测试结束时自动清理。
func harnessNew(t *testing.T, sc *fakeacp.Scenario, opts ...harnessOption) *harness {
	t.Helper()
	var o harnessOptions
	for _, opt := range opts {
		opt(&o)
	}
	world, err := fakeacp.NewWorld(sc)
	if err != nil {
		t.Fatalf("Fake 场景无效：%v", err)
	}
	logs := &harnessLogBuf{}
	red := redact.New()
	logger := redact.NewLogger(logs, red)
	h := &harness{t: t, world: world, logs: logs, clock: kiro.SystemClock()}
	if o.manual {
		h.manual = kiro.NewManualClock(time.Time{})
		h.clock = h.manual
	}
	h.prober = &harnessProber{report: harnessReadyReport()}
	if o.report != nil {
		h.prober.report = *o.report
	}
	h.prov = &harnessProvider{world: world, log: logger, prober: h.prober}
	h.client = kiro.NewACPClient(h.prov, kiro.ClientOptions{Logger: logger})
	smCfg := kiro.SessionManagerConfig{Client: h.client, Logger: logger, Now: h.clock.Now}
	for _, f := range o.smConfig {
		f(&smCfg)
	}
	h.sm = kiro.NewSessionManager(smCfg)
	cfg := Config{
		Client:       h.client,
		Sessions:     h.sm,
		Prober:       h.prober,
		CloseProcess: h.closeProcess,
		Clock:        h.clock,
		Logger:       logger,
		Redactor:     red,
	}
	for _, f := range o.config {
		f(&cfg)
	}
	h.a = New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	h.ctx = ctx
	t.Cleanup(func() {
		h.cleanup()
		cancel()
	})
	if !o.noStart {
		sctx, scancel := context.WithTimeout(ctx, harnessTimeout)
		defer scancel()
		if _, err := h.client.EnsureStarted(sctx); err != nil {
			t.Fatalf("启动 Fake 实例失败：%v", err)
		}
	}
	return h
}

// cleanup 在测试结束时依次调用 Adapter.Close（骨架阶段是桩，实现后它关闭会话并调用 CloseProcess）、SessionManager.Close
// （可重复调用）并结束全部 Fake 实例，错误被忽略。
func (h *harness) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), harnessTimeout)
	defer cancel()
	_ = h.a.Close(ctx)
	_ = h.sm.Close(ctx)
	h.prov.close()
}

// closeProcess 是装置交给 Config.CloseProcess 的函数：记录调用次数并结束全部 Fake 实例。
func (h *harness) closeProcess() error {
	h.closeCalls.Add(1)
	h.prov.close()
	return nil
}

// processCloses 返回 Config.CloseProcess 的调用次数。
func (h *harness) processCloses() int { return int(h.closeCalls.Load()) }

// reqCtx 返回相当于 bridgeserver 交给适配器方法的请求 context：期限 harnessRequestTimeout，测试结束时取消。
func (h *harness) reqCtx() context.Context {
	ctx, cancel := context.WithTimeout(h.ctx, harnessRequestTimeout)
	h.t.Cleanup(cancel)
	return ctx
}

// cwdOf 返回 Fake 中该会话的工作目录（session/list 记录的 cwd）；会话不存在时为空串。
func (h *harness) cwdOf(sessionID string) string {
	info, _ := h.world.Session(sessionID)
	return info.Cwd
}

// native 返回 Hub 传给适配器的 NativeSession：PluginID 为 kiro，NativeSessionID 与 NativeThreadID 为 sessionID，Cwd 为
// Fake 中该会话的工作目录（不存在时为空串）。
func (h *harness) native(sessionID string) pluginbridge.NativeSession {
	return pluginbridge.NativeSession{PluginID: PluginID, NativeSessionID: sessionID, NativeThreadID: sessionID, Cwd: h.cwdOf(sessionID)}
}

// prompt 直接经 SessionManager 以文本在会话上发起插件 Turn（不经 Adapter.Send，send 实现之前的各组测试也能用），返回受理
// 或期限内尚未受理的 Turn；cwd 取 Fake 中该会话的工作目录。出错时测试失败。
func (h *harness) prompt(sessionID, text string) *kiro.Turn {
	h.t.Helper()
	turn, err := h.sm.Prompt(h.reqCtx(), kiro.PromptParams{
		SessionID: sessionID,
		Cwd:       h.cwdOf(sessionID),
		Prompt:    []kiro.ContentBlock{kiro.TextBlock(text)},
	})
	if err != nil {
		h.t.Fatalf("经 SessionManager 发起 Turn 失败：%v", err)
	}
	return turn
}

// waitTurn 等待 Turn 收尾完成（终态已交给 TurnEnded 钩子、仍待处理的审批已收敛、计数已释放），返回终态记录；超过
// harnessTimeout 时测试失败。
func (h *harness) waitTurn(turn *kiro.Turn) kiro.TurnRecord {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.ctx, harnessTimeout)
	defer cancel()
	rec, err := turn.Wait(ctx)
	if err != nil {
		h.t.Fatalf("等待 Turn 结束失败：%v", err)
	}
	return rec
}

// subscribe 调用 Adapter.Subscribe 并在后台收集事件。交给适配器的 ctx 相当于 bridgeserver 的流 context：stop 或测试结束
// 时取消（unsubscribe）。Subscribe 返回错误时测试失败。
func (h *harness) subscribe(session pluginbridge.NativeSession) *harnessCollector[pluginbridge.PluginEvent] {
	h.t.Helper()
	ctx, cancel := context.WithCancel(h.ctx)
	h.t.Cleanup(cancel)
	ch, err := h.a.Subscribe(ctx, session)
	if err != nil {
		cancel()
		h.t.Fatalf("Subscribe 失败：%v", err)
	}
	return harnessCollect(h.t, cancel, ch)
}

// readHistory 调用 Adapter.ReadHistoryStream 并在后台收集事件；stop 相当于 cancelHistoryStream。返回错误时测试失败。
// 等待流结束用 waitFor("历史流结束", harnessHistoryDone)。
func (h *harness) readHistory(session pluginbridge.NativeSession, req pluginbridge.HistoryStreamRequest) *harnessCollector[pluginbridge.HistoryStreamEvent] {
	h.t.Helper()
	ctx, cancel := context.WithCancel(h.ctx)
	h.t.Cleanup(cancel)
	ch, err := h.a.ReadHistoryStream(ctx, session, req)
	if err != nil {
		cancel()
		h.t.Fatalf("ReadHistoryStream 失败：%v", err)
	}
	return harnessCollect(h.t, cancel, ch)
}

// harnessHistoryDone 匹配结束历史流的 end 与 error 事件。
func harnessHistoryDone(e pluginbridge.HistoryStreamEvent) bool {
	return e.Type == "end" || e.Type == "error"
}

// crash 强制结束当前的 Fake 实例（模拟 kiro-cli 意外退出），等连接关闭后返回；之后需要 Kiro CLI 的调用会启动新实例。
// 需要时再调用 h.sm.ProcessExited()（入口把它接到 Supervisor.OnExit）。
func (h *harness) crash() { h.prov.crash(h.t) }

// observed 返回 ACPClient 报告给 ConnProvider 的调用结果（kiro.CallObserver），例如确认需要认证的错误已被观察到。
func (h *harness) observed() []harnessCall { return h.prov.calls() }

// logLines 返回插件（Adapter、ACPClient、SessionManager）写的日志行。
func (h *harness) logLines() []string { return h.logs.lines() }

// ---- Fake 的记录 ----

// log 返回 Fake 截至此刻的全部记录（fakeacp.Log：Requests、Calls、CallsFor、Count、Spans、OpenSessions、UnpairedOpens、
// PermissionReplies、NotificationsIn……）。
func (h *harness) log() *fakeacp.Log { return h.world.Log() }

// waitLog 等待 Fake 的记录满足 cond，返回满足时的快照；超过 harnessTimeout 时测试失败。
func (h *harness) waitLog(what string, cond func(*fakeacp.Log) bool) *fakeacp.Log {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.ctx, harnessTimeout)
	defer cancel()
	log, err := h.world.WaitLog(ctx, cond)
	if err != nil {
		h.t.Fatalf("等待 Fake 记录%s超时", what)
	}
	return log
}

// mark 返回 Fake 当前最后一条记录的序号，配合 requestsSince 断言“此后没有向 Kiro CLI 发请求”。
func (h *harness) mark() int64 {
	recs := h.world.Log().Records
	if len(recs) == 0 {
		return 0
	}
	return recs[len(recs)-1].Seq
}

// requestsSince 返回序号大于 mark 的、插件发给 Fake 的请求与通知（Kind 为 request 或 notification-in，后者例如
// session/cancel）。对审批请求的回复不在其中，用 h.log().PermissionReplies() 查看。
func (h *harness) requestsSince(mark int64) []fakeacp.Record {
	var out []fakeacp.Record
	for _, r := range h.world.Log().Records {
		if r.Seq > mark && (r.Kind == fakeacp.KindRequest || r.Kind == fakeacp.KindNotifyIn) {
			out = append(out, r)
		}
	}
	return out
}

// callsFor 返回 Fake 收到的、某会话的某方法请求；method 为空时不限方法。
func (h *harness) callsFor(method, sessionID string) []fakeacp.Record {
	var out []fakeacp.Record
	for _, r := range h.world.Log().CallsFor(sessionID) {
		if method == "" || r.Method == method {
			out = append(out, r)
		}
	}
	return out
}

// waitReleased 等待会话在 Fake 中没有打开（每次打开都已以 session/close 或进程退出关闭），超过 harnessTimeout 时测试失败。
func (h *harness) waitReleased(sessionID string) {
	h.t.Helper()
	h.waitLog("会话 "+sessionID+" 关闭", func(l *fakeacp.Log) bool {
		return !slices.Contains(l.OpenSessions(), sessionID)
	})
}

// eventually 每 5 毫秒检查一次 cond，直到为 true；超过 harnessTimeout 时测试失败。
func (h *harness) eventually(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(harnessTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			h.t.Fatalf("等待%s超时", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ---- 事件收集 ----

// harnessCollector 在后台收集 channel 推送的元素（订阅的 Plugin_Event 或历史流的事件），直到 channel 关闭。
type harnessCollector[T any] struct {
	t      *testing.T
	cancel context.CancelFunc

	mu      sync.Mutex
	items   []T
	closed  bool
	changed chan struct{} // 收到新元素或 channel 关闭时关闭并换新
}

func harnessCollect[T any](t *testing.T, cancel context.CancelFunc, ch <-chan T) *harnessCollector[T] {
	c := &harnessCollector[T]{t: t, cancel: cancel, changed: make(chan struct{})}
	go func() {
		for item := range ch {
			c.mu.Lock()
			c.items = append(c.items, item)
			c.notifyLocked()
			c.mu.Unlock()
		}
		c.mu.Lock()
		c.closed = true
		c.notifyLocked()
		c.mu.Unlock()
	}()
	return c
}

func (c *harnessCollector[T]) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// snapshot 返回截至此刻收到的元素，按到达顺序。
func (c *harnessCollector[T]) snapshot() []T {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.items)
}

// waitFor 返回第一个满足 match 的元素（包括已经收到的）；超过 harnessTimeout，或 channel 关闭时仍没有，测试失败。
func (c *harnessCollector[T]) waitFor(what string, match func(T) bool) T {
	c.t.Helper()
	deadline := time.After(harnessTimeout)
	for {
		c.mu.Lock()
		for _, item := range c.items {
			if match(item) {
				c.mu.Unlock()
				return item
			}
		}
		closed, changed, n := c.closed, c.changed, len(c.items)
		c.mu.Unlock()
		if closed {
			c.t.Fatalf("等待%s时 channel 已关闭（共收到 %d 项）", what, n)
		}
		select {
		case <-changed:
		case <-deadline:
			c.t.Fatalf("等待%s超时（已收到 %d 项）", what, n)
		}
	}
}

// waitClosed 等待适配器关闭 channel；超过 harnessTimeout 时测试失败。
func (c *harnessCollector[T]) waitClosed(what string) {
	c.t.Helper()
	deadline := time.After(harnessTimeout)
	for {
		c.mu.Lock()
		closed, changed := c.closed, c.changed
		c.mu.Unlock()
		if closed {
			return
		}
		select {
		case <-changed:
		case <-deadline:
			c.t.Fatalf("等待%s超时：channel 没有关闭", what)
		}
	}
}

// isClosed 报告适配器是否已关闭 channel。
func (c *harnessCollector[T]) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// stop 取消交给适配器的流 context，相当于 unsubscribe 或 cancelHistoryStream。
func (c *harnessCollector[T]) stop() { c.cancel() }

// ---- 场景与消息 ----

// harnessSessionScenario 返回预置若干空闲本机会话的场景：第 i 个（从 1 开始）会话的 cwd 为 /workspace/harness-<i>，标题为
// “测试会话 <i>”；其余为 Fake 的默认行为（Kiro CLI 3.7.0 的目录，Autopilot 为 on，prompt 回复“好的，已收到。”）。
func harnessSessionScenario(sessionIDs ...string) *fakeacp.Scenario {
	sc := &fakeacp.Scenario{}
	for i, id := range sessionIDs {
		sc.Sessions = append(sc.Sessions, fakeacp.SessionSpec{
			SessionID: id,
			Cwd:       fmt.Sprintf("/workspace/harness-%d", i+1),
			Title:     fmt.Sprintf("测试会话 %d", i+1),
		})
	}
	return sc
}

// harnessConformanceScenario 读取一致性驱动的场景 conformance/driver/testdata/conformance.json：有 21 个历史 Turn 的会话、
// 各种 status 的会话、带标签的 prompt 规则与闸门（h.world.OpenGate 打开），模型目录公布 effortLevel。
func harnessConformanceScenario(t *testing.T) *fakeacp.Scenario {
	t.Helper()
	return harnessLoadScenario(t, "conformance", "driver", "testdata", "conformance.json")
}

// harnessExampleScenario 读取 Fake 的示例场景 conformance/fakeacp/testdata/scenarios/example.json：含历史 Turn、被其他
// 客户端占用且有进行中 Turn 的会话、remote 会话，以及审批、长任务与额度用尽的 prompt 规则。
func harnessExampleScenario(t *testing.T) *fakeacp.Scenario {
	t.Helper()
	return harnessLoadScenario(t, "conformance", "fakeacp", "testdata", "scenarios", "example.json")
}

// harnessLoadScenario 读取仓库根目录下 parts 指定的场景文件（测试的工作目录是 internal/adapter）。
func harnessLoadScenario(t *testing.T, parts ...string) *fakeacp.Scenario {
	t.Helper()
	path := filepath.Join(append([]string{"..", ".."}, parts...)...)
	sc, err := fakeacp.LoadScenario(path)
	if err != nil {
		t.Fatalf("读取场景 %s 失败：%v", filepath.ToSlash(path), err)
	}
	return sc
}

// harnessMsgSeq 为 harnessMessage 生成不重复的 PrismMessageID。
var harnessMsgSeq atomic.Int64

// harnessMessage 构造 Hub 发来的 InboundMessage：PrismMessageID 每次不同，SourceDevice 为 harness。
func harnessMessage(text string, attachments ...pluginbridge.Attachment) pluginbridge.InboundMessage {
	return pluginbridge.InboundMessage{
		PrismMessageID: fmt.Sprintf("harness-msg-%d", harnessMsgSeq.Add(1)),
		Text:           text,
		Attachments:    attachments,
		SourceDevice:   "harness",
		Timestamp:      time.Now().UTC(),
		Metadata:       map[string]string{},
	}
}

// harnessIsNotImplemented 报告 err 是否是骨架阶段桩方法的“尚未实现”错误。
func harnessIsNotImplemented(err error) bool { return errors.Is(err, errNotImplemented) }
