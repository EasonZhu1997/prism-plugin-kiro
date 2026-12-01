package kiro

// 本文件以 TestMain 构建的 fake-kiro-cli（真实子进程）为后端测试 Supervisor（任务 14.1）：启动参数、单实例、initialize
// 参数、处理器注册、30 秒初始化超时、认证错误与恢复路径、拒绝 V3 引擎、退避序列、5 次失败后停止与 probe 恢复、意外
// 退出、不重发 prompt、Close 在 5 秒内结束进程，以及从未调用认证方法。期限经 ManualClock 推进，不做真实等待。
// 场景写在文件中（FAKEACP_SCENARIO），测试可以改写它，之后启动的进程按新场景运行；每个进程把记录写到
// FAKEACP_RECORD_DIR，测试用 fakeacp.ReadLogDir 读取。测试辅助以 supTest 为前缀命名。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const (
	// supTestTimeout 是测试中真实等待的上限。
	supTestTimeout = 20 * time.Second
	// supTestClientVersion 是测试注入的插件版本，应原样出现在 initialize 的 clientInfo.version 中。
	supTestClientVersion = "9.8.7-test"
)

// supTestLogBuf 是并发安全的日志缓冲。
type supTestLogBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (w *supTestLogBuf) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *supTestLogBuf) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// supTestRig 把 Supervisor、ManualClock、场景文件、记录目录与捕获的日志组装在一起。
type supTestRig struct {
	t        *testing.T
	sup      *Supervisor
	clock    *ManualClock
	exe      string
	scenario string // 场景文件，之后启动的 fake-kiro-cli 按它运行
	records  string // FAKEACP_RECORD_DIR
	logs     *supTestLogBuf
	log      *redact.Logger
	exits    chan ProcessExit

	envMu sync.Mutex
	env   map[string]string // 注入 Locator 的环境变量
}

// supTestNewRig 返回以 sc 为场景（nil 为默认场景）的测试装置；opts 可以修改 SupervisorConfig。
func supTestNewRig(t *testing.T, sc *fakeacp.Scenario, opts ...func(*SupervisorConfig)) *supTestRig {
	t.Helper()
	exe := mainTestFakeCLIPath(t)
	dir := t.TempDir()
	logs := &supTestLogBuf{}
	r := &supTestRig{
		t:        t,
		clock:    NewManualClock(time.Time{}),
		exe:      exe,
		scenario: filepath.Join(dir, "scenario.json"),
		records:  filepath.Join(dir, "records"),
		logs:     logs,
		log:      redact.NewLogger(logs, redact.New()),
		exits:    make(chan ProcessExit, 64),
		env:      map[string]string{EnvKiroCLI: exe},
	}
	r.writeScenario(sc)
	cfg := SupervisorConfig{
		Locator:       NewLocator(LocatorConfig{Getenv: r.getenv, Logger: r.log}),
		ClientVersion: supTestClientVersion,
		Clock:         r.clock,
		Logger:        r.log,
		Env:           []string{fakeacp.EnvScenario + "=" + r.scenario, fakeacp.EnvRecordDir + "=" + r.records},
	}
	for _, o := range opts {
		o(&cfg)
	}
	r.sup = NewSupervisor(cfg)
	r.sup.OnExit(func(e ProcessExit) {
		select {
		case r.exits <- e:
		default:
		}
	})
	t.Cleanup(func() {
		r.close()
		if t.Failed() {
			t.Logf("插件日志：\n%s", logs.String())
		}
	})
	return r
}

func (r *supTestRig) getenv(key string) string {
	r.envMu.Lock()
	defer r.envMu.Unlock()
	return r.env[key]
}

func (r *supTestRig) setEnv(key, value string) {
	r.envMu.Lock()
	defer r.envMu.Unlock()
	r.env[key] = value
}

// writeScenario 改写场景文件；只在没有进程正在启动时调用。
func (r *supTestRig) writeScenario(sc *fakeacp.Scenario) {
	r.t.Helper()
	if sc == nil {
		sc = &fakeacp.Scenario{}
	}
	if err := sc.WriteFile(r.scenario); err != nil {
		r.t.Fatalf("写场景文件失败：%v", err)
	}
}

// close 关闭 Supervisor；进程不响应 stdin 关闭时推进虚拟时间，直到 Close 返回。
func (r *supTestRig) close() {
	done := make(chan error, 1)
	go func() { done <- r.sup.Close() }()
	deadline := time.After(supTestTimeout)
	for {
		select {
		case <-done:
			return
		case <-deadline:
			r.t.Errorf("Close 没有在 %v 内返回", supTestTimeout)
			return
		case <-time.After(5 * time.Millisecond):
			if p := r.clock.Pending(); len(p) > 0 {
				r.clock.Advance(p[0])
			}
		}
	}
}

// recordLog 读取全部 fake-kiro-cli 进程的记录。
func (r *supTestRig) recordLog() *fakeacp.Log {
	r.t.Helper()
	l, err := fakeacp.ReadLogDir(r.records)
	if err != nil {
		r.t.Fatalf("读取 Fake 的记录失败：%v", err)
	}
	return l
}

// acpStarts 返回以 acp 子命令启动的进程的启动记录（不含 VersionChecker 的 --version；它不带记录目录）。
func (r *supTestRig) acpStarts() []fakeacp.Record {
	r.t.Helper()
	var out []fakeacp.Record
	for _, s := range r.recordLog().Starts() {
		if len(s.Args) > 0 && s.Args[0] == "acp" {
			out = append(out, s)
		}
	}
	return out
}

// nextExit 等待下一个进程退出通知。
func (r *supTestRig) nextExit() ProcessExit {
	r.t.Helper()
	select {
	case e := <-r.exits:
		return e
	case <-time.After(supTestTimeout):
		r.t.Fatal("等待进程退出通知超时")
		return ProcessExit{}
	}
}

// connAsync 在后台调用 Conn，返回它的错误。
func (r *supTestRig) connAsync() <-chan error {
	errc := make(chan error, 1)
	go func() {
		_, _, err := r.sup.Conn(context.Background())
		errc <- err
	}()
	return errc
}

// supTestContext 返回带 supTestTimeout 期限的 ctx。
func supTestContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), supTestTimeout)
	t.Cleanup(cancel)
	return ctx
}

// supTestRecv 在 supTestTimeout 内从 errc 取得错误。
func supTestRecv(t *testing.T, errc <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-errc:
		return err
	case <-time.After(supTestTimeout):
		t.Fatalf("等待%s超时", what)
		return nil
	}
}

// supTestEventually 每 10 毫秒检查一次 cond，最多 supTestTimeout。
func supTestEventually(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(supTestTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("等待%s超时", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// supTestAwaitTimer 等待恰好一个计时器处于待触发状态，并确认它的剩余时长为 want。
func supTestAwaitTimer(t *testing.T, c *ManualClock, want time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), supTestTimeout)
	defer cancel()
	if err := c.WaitPending(ctx, 1); err != nil {
		t.Fatalf("等待 %v 的计时器超时", want)
	}
	if got := c.Pending(); !slices.Equal(got, []time.Duration{want}) {
		t.Fatalf("待触发的计时器 = %v，期望 [%v]", got, want)
	}
}

// supTestWantState 断言诊断的 state 与 code，以及 Available 与 UnavailableReason 的一致性（需求 7.3、7.9）。
func supTestWantState(t *testing.T, rep DiagnosticReport, state, code string) {
	t.Helper()
	d := rep.Diagnostic
	if d.State != state || d.Code != code {
		t.Fatalf("诊断 = %s/%s（%s），期望 %s/%s", d.State, d.Code, d.Summary, state, code)
	}
	if rep.Available != (state == DiagStateReady) {
		t.Errorf("state 为 %s 时 Available = %v", state, rep.Available)
	}
	if !rep.Available && rep.UnavailableReason != d.Summary {
		t.Errorf("UnavailableReason = %q，应与 summary %q 一致", rep.UnavailableReason, d.Summary)
	}
}

// supTestWantUnavailable 断言 err 是 Reason 与当前诊断一致的 *UnavailableError。
func supTestWantUnavailable(t *testing.T, r *supTestRig, err error) *UnavailableError {
	t.Helper()
	var ue *UnavailableError
	if !errors.As(err, &ue) {
		t.Fatalf("错误应为 *UnavailableError，实际 %T：%v", err, err)
	}
	if rep := r.sup.Report(); ue.Reason != rep.UnavailableReason {
		t.Errorf("错误说明 %q 应与诊断的 UnavailableReason %q 一致", ue.Reason, rep.UnavailableReason)
	}
	return ue
}

// supTestNoAuthenticate 断言全部进程都没有收到认证请求（需求 4.7）。
func supTestNoAuthenticate(t *testing.T, l *fakeacp.Log) {
	t.Helper()
	for _, m := range l.Methods() {
		if m == "authenticate" || strings.HasPrefix(m, "_kiro/auth") {
			t.Errorf("插件不应调用认证方法，却调用了 %s", m)
		}
	}
}

// 覆盖：需求 4.1（以固定参数 acp --agent-engine=v3 启动，不含 --agent、--model、--effort、--trust-all-tools、
// --trust-tools 与 --auth-method=client）、4.3（initialize 声明 protocolVersion 1、clientInfo 为 prism-plugin-kiro 与插件
// 版本，clientCapabilities 为空对象）、4.4（Supervisor 自己只发 initialize 与 session/list；ACPClient 在首个 session/new
// 之前为连接注册处理器，prompt 的更新照常送达）、4.7（从未调用认证方法）、7.2（启动中与等待 Initialize_Result 时为
// connecting）、7.3（initialize 完成且 session/list 成功后为 ready）、7.6（actual_version 取自 kiro-cli --version）
func TestSupervisorStartArgsAndInitialize(t *testing.T) {
	r := supTestNewRig(t, &fakeacp.Scenario{Quiet: true, Initialize: fakeacp.InitializeSpec{DelayMs: 800}})
	ctx := supTestContext(t)

	supTestWantState(t, r.sup.Probe(), DiagStateConnecting, DiagCodeRuntimeConnecting)
	supTestEventually(t, func() bool { return r.recordLog().Count(MethodInitialize) == 1 }, "Fake 收到 initialize")
	supTestWantState(t, r.sup.Report(), DiagStateConnecting, DiagCodeRuntimeConnecting)

	conn, init, err := r.sup.Conn(ctx)
	if err != nil || conn == nil {
		t.Fatalf("Conn = %v, %v", conn, err)
	}
	if !init.AgentCapabilities.LoadSession || !bool(init.AgentCapabilities.SessionCapabilities.List) ||
		!bool(init.AgentCapabilities.SessionCapabilities.Close) {
		t.Errorf("Initialize_Result 的能力 = %+v", init.AgentCapabilities)
	}
	if cur, _, ok := r.sup.Current(); !ok || cur != conn {
		t.Errorf("Current 应返回同一个连接")
	}
	supTestEventually(t, func() bool { return r.sup.Report().Available }, "诊断变为 ready")
	supTestWantState(t, r.sup.Report(), DiagStateReady, DiagCodeReady)
	if d := r.sup.Diagnostic(); d.State != DiagStateReady || d.Component != DiagnosticComponent {
		t.Errorf("Diagnostic = %+v", d)
	}
	supTestEventually(t, func() bool { return r.sup.Report().Diagnostic.ActualVersion == "3.7.0" }, "actual_version 为 3.7.0")

	client := NewACPClient(r.sup, ClientOptions{Logger: r.log})
	var mu sync.Mutex
	updates := 0
	client.OnSessionUpdate(func(string, SessionUpdate) {
		mu.Lock()
		updates++
		mu.Unlock()
	})
	cfg, err := client.SessionNew(ctx, NewSessionParams{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("SessionNew 失败：%v", err)
	}
	h, err := client.Prompt(ctx, cfg.SessionID, []ContentBlock{TextBlock("你好")})
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	if res, err := h.Wait(ctx); err != nil || res.StopReason != StopReasonEndTurn {
		t.Fatalf("Turn = %+v, %v", res, err)
	}
	if err := client.SessionClose(ctx, cfg.SessionID); err != nil {
		t.Fatalf("SessionClose 失败：%v", err)
	}
	mu.Lock()
	got := updates
	mu.Unlock()
	if got == 0 {
		t.Errorf("处理器应在首个 session/new 之前注册，prompt 的更新应送达回调")
	}

	l := r.recordLog()
	starts := r.acpStarts()
	if len(starts) != 1 || !slices.Equal(starts[0].Args, []string{"acp", "--agent-engine=v3"}) {
		t.Fatalf("启动记录 = %+v，期望一次 acp --agent-engine=v3", starts)
	}
	for _, a := range starts[0].Args {
		for _, bad := range []string{"--agent", "--model", "--effort", "--trust-all-tools", "--trust-tools", "--auth-method"} {
			if a == bad || strings.HasPrefix(a, bad+"=") {
				t.Errorf("启动参数不应含 %s", a)
			}
		}
	}

	calls := l.Calls(MethodInitialize)
	if len(calls) != 1 {
		t.Fatalf("initialize 调用了 %d 次", len(calls))
	}
	var p struct {
		ProtocolVersion    *int                       `json:"protocolVersion"`
		ClientCapabilities map[string]json.RawMessage `json:"clientCapabilities"`
		ClientInfo         struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"clientInfo"`
	}
	if err := json.Unmarshal(calls[0].Params, &p); err != nil {
		t.Fatalf("解析 initialize 参数失败：%v", err)
	}
	if p.ProtocolVersion == nil || *p.ProtocolVersion != 1 {
		t.Errorf("protocolVersion 应为 1：%s", calls[0].Params)
	}
	if p.ClientCapabilities == nil || len(p.ClientCapabilities) != 0 {
		t.Errorf("clientCapabilities 应为空对象：%s", calls[0].Params)
	}
	if p.ClientInfo.Name != ClientInfoName || p.ClientInfo.Version != supTestClientVersion {
		t.Errorf("clientInfo = %+v，期望 %s %s", p.ClientInfo, ClientInfoName, supTestClientVersion)
	}

	methods := l.Methods()
	first := slices.Index(methods, MethodSessionNew)
	if first < 0 {
		t.Fatalf("记录中没有 session/new：%v", methods)
	}
	for _, m := range methods[:first] {
		if m != MethodInitialize && m != MethodSessionList {
			t.Errorf("Supervisor 只应发 initialize 与 session/list，session/new 之前出现了 %s", m)
		}
	}
	supTestNoAuthenticate(t, l)
}

// 覆盖：需求 4.2（至多一个 Kiro_ACP_Process，所有会话共用：并发的 Conn 共享同一次启动与同一个连接，运行中的 probe
// 不再启动进程，两个会话都在同一个进程中打开）
func TestSupervisorSingleSharedProcess(t *testing.T) {
	r := supTestNewRig(t, &fakeacp.Scenario{Quiet: true})
	ctx := supTestContext(t)
	const n = 12
	conns := make([]*Conn, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conns[i], _, errs[i] = r.sup.Conn(ctx)
		}()
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil || conns[i] == nil || conns[i] != conns[0] {
			t.Fatalf("第 %d 个 Conn = %p, %v，应与第一个相同", i, conns[i], errs[i])
		}
	}
	for range 3 {
		r.sup.Probe()
	}
	client := NewACPClient(r.sup, ClientOptions{Logger: r.log})
	a, err := client.SessionNew(ctx, NewSessionParams{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("SessionNew 失败：%v", err)
	}
	b, err := client.SessionNew(ctx, NewSessionParams{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("SessionNew 失败：%v", err)
	}
	for _, id := range []string{a.SessionID, b.SessionID} {
		if err := client.SessionClose(ctx, id); err != nil {
			t.Fatalf("SessionClose 失败：%v", err)
		}
	}
	if starts := r.acpStarts(); len(starts) != 1 {
		t.Fatalf("应只启动 1 个进程，实际 %d 个", len(starts))
	}
	news := r.recordLog().Calls(MethodSessionNew)
	if len(news) != 2 || news[0].Proc != news[1].Proc {
		t.Errorf("两个会话应在同一个进程中打开：%+v", news)
	}
}

// 覆盖：需求 4.5（启动后 30 秒内没有 Initialize_Result 时结束进程，上报 state 为 unavailable 的诊断）、7.2（等待
// Initialize_Result 期间为 connecting）
func TestSupervisorInitializeTimeout(t *testing.T) {
	r := supTestNewRig(t, &fakeacp.Scenario{Initialize: fakeacp.InitializeSpec{NoResponse: true}})
	errc := r.connAsync()
	supTestAwaitTimer(t, r.clock, DefaultInitTimeout)
	supTestEventually(t, func() bool { return r.recordLog().Count(MethodInitialize) == 1 }, "Fake 收到 initialize")
	supTestWantState(t, r.sup.Report(), DiagStateConnecting, DiagCodeRuntimeConnecting)

	r.clock.Advance(DefaultInitTimeout - time.Second)
	select {
	case err := <-errc:
		t.Fatalf("29 秒时不应放弃启动：%v", err)
	case e := <-r.exits:
		t.Fatalf("29 秒时不应结束进程：%+v", e)
	case <-time.After(100 * time.Millisecond):
	}
	r.clock.Advance(time.Second)
	err := supTestRecv(t, errc, "初始化超时后 Conn 返回")
	if !errors.Is(err, errInitTimeout) {
		t.Errorf("错误应说明初始化超时：%v", err)
	}
	supTestWantUnavailable(t, r, err)
	if e := r.nextExit(); e.Initialized || e.Unexpected || e.Generation != 1 {
		t.Errorf("退出通知 = %+v，期望未初始化、由插件结束的第 1 个进程", e)
	}
	rep := r.sup.Report()
	supTestWantState(t, rep, DiagStateUnavailable, DiagCodeRuntimeUnavailable)
	if !strings.Contains(rep.Diagnostic.Summary, "30 秒") {
		t.Errorf("summary 应说明 30 秒内没有完成初始化：%q", rep.Diagnostic.Summary)
	}
	if !slices.Contains(rep.Diagnostic.Actions, DiagActionRecheck) {
		t.Errorf("actions 应含 recheck：%v", rep.Diagnostic.Actions)
	}
	// 进程被强制结束，没有机会写退出记录。
	if exits := r.recordLog().Exits(); len(exits) != 0 {
		t.Errorf("进程应被强制结束，而不是自行退出：%+v", exits)
	}
}

// 覆盖：需求 4.6（请求返回需要认证的错误时上报 needs_configuration，detail 与操作的错误都提示在终端运行
// kiro-cli login）、4.7（从未调用认证方法）、7.3（登录后重新检查，probe 在后台发起的 session/list 成功即恢复为 ready）、
// 7.13（额度用尽不改变诊断）
func TestSupervisorAuthRequired(t *testing.T) {
	t.Run("登录后重新检查即恢复", func(t *testing.T) {
		// 启动后的第一次 session/list 返回未登录；之后 Fake 视为已登录（相当于用户在终端完成了登录），
		// 并把后续的 session/list 延迟 300 毫秒，以确认 probe 不等待结果、同一时刻至多发起一个。
		r := supTestNewRig(t, &fakeacp.Scenario{
			Quiet:  true,
			Auth:   fakeacp.AuthSpec{State: fakeacp.AuthSignedOut, RecoverAfter: 1},
			Faults: []fakeacp.Fault{{Method: MethodSessionList, Skip: 1, DelayMs: 300}},
		})
		if _, _, err := r.sup.Conn(supTestContext(t)); err != nil {
			t.Fatalf("Conn 失败：%v", err)
		}
		supTestEventually(t, func() bool { return r.sup.Report().Diagnostic.State == DiagStateNeedsConfiguration },
			"诊断变为 needs_configuration")
		rep := r.sup.Report()
		supTestWantState(t, rep, DiagStateNeedsConfiguration, DiagCodeAuthRequired)
		if !strings.Contains(rep.Diagnostic.Detail, "kiro-cli login") || !strings.Contains(rep.Diagnostic.Summary, "kiro-cli login") {
			t.Errorf("诊断应提示在终端运行 kiro-cli login：%+v", rep.Diagnostic)
		}
		for range 5 {
			start := time.Now()
			r.sup.Probe()
			if d := time.Since(start); d > time.Second {
				t.Errorf("probe 不应等待 session/list，耗时 %v", d)
			}
		}
		supTestEventually(t, func() bool { return r.sup.Report().Available }, "重新检查后恢复为 ready")
		l := r.recordLog()
		if n := l.Count(MethodSessionList); n != 2 {
			t.Errorf("session/list 应恰好两次（启动后一次、恢复一次），实际 %d 次", n)
		}
		supTestNoAuthenticate(t, l)
	})

	t.Run("请求的认证错误", func(t *testing.T) {
		r := supTestNewRig(t, &fakeacp.Scenario{
			Quiet: true,
			Auth:  fakeacp.AuthSpec{State: fakeacp.AuthTokenInvalid, Methods: []string{MethodSessionNew}},
		})
		ctx := supTestContext(t)
		client := NewACPClient(r.sup, ClientOptions{Logger: r.log})
		if _, _, err := r.sup.Conn(ctx); err != nil {
			t.Fatalf("Conn 失败：%v", err)
		}
		supTestEventually(t, func() bool { return r.sup.Report().Available }, "诊断变为 ready")
		_, err := client.SessionNew(ctx, NewSessionParams{Cwd: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), "kiro-cli login") {
			t.Fatalf("SessionNew 应返回提示 kiro-cli login 的错误：%v", err)
		}
		rep := r.sup.Report()
		supTestWantState(t, rep, DiagStateNeedsConfiguration, DiagCodeAuthRequired)
		if !strings.Contains(rep.Diagnostic.Detail, "kiro-cli login") {
			t.Errorf("detail 应提示在终端运行 kiro-cli login：%q", rep.Diagnostic.Detail)
		}
		supTestNoAuthenticate(t, r.recordLog())
	})

	t.Run("额度用尽不改变诊断", func(t *testing.T) {
		r := supTestNewRig(t, &fakeacp.Scenario{Quiet: true, Prompt: fakeacp.PromptSpec{Default: &fakeacp.TurnSpec{
			Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "处理中"}},
			Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetUsageLimit},
		}}})
		ctx := supTestContext(t)
		client := NewACPClient(r.sup, ClientOptions{Logger: r.log})
		if _, _, err := r.sup.Conn(ctx); err != nil {
			t.Fatalf("Conn 失败：%v", err)
		}
		supTestEventually(t, func() bool { return r.sup.Report().Available }, "诊断变为 ready")
		cfg, err := client.SessionNew(ctx, NewSessionParams{Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("SessionNew 失败：%v", err)
		}
		h, err := client.Prompt(ctx, cfg.SessionID, []ContentBlock{TextBlock("你好")})
		if err != nil {
			t.Fatalf("Prompt 失败：%v", err)
		}
		var usage *UsageLimitReachedError
		if _, err := h.Wait(ctx); !errors.As(err, &usage) {
			t.Fatalf("Turn 应以额度用尽结束：%v", err)
		}
		_ = client.SessionClose(ctx, cfg.SessionID)
		supTestWantState(t, r.sup.Report(), DiagStateReady, DiagCodeReady)
	})
}

// 覆盖：需求 7.5（kiro-cli 拒绝 --agent-engine=v3 时上报 incompatible，detail 提示升级 Kiro CLI）、4.1
func TestSupervisorEngineRejected(t *testing.T) {
	r := supTestNewRig(t, &fakeacp.Scenario{RejectEngineV3: true})
	_, _, err := r.sup.Conn(supTestContext(t))
	supTestWantUnavailable(t, r, err)
	rep := r.sup.Report()
	supTestWantState(t, rep, DiagStateIncompatible, DiagCodeEngineUnsupported)
	if d := rep.Diagnostic.Detail; !strings.Contains(d, "kiro-cli update") || !strings.Contains(d, "--agent-engine") {
		t.Errorf("detail 应指出不支持 --agent-engine=v3 并提示升级：%q", d)
	}
	if e := r.nextExit(); e.Initialized || !e.Unexpected || e.ExitCode != 2 {
		t.Errorf("退出通知 = %+v，期望未初始化、以退出码 2 自行退出", e)
	}
	if starts := r.acpStarts(); len(starts) != 1 || !slices.Equal(starts[0].Args, supervisorArgs) {
		t.Errorf("启动记录 = %+v", starts)
	}
}

// 覆盖：需求 4.9（连续启动失败时，下一次启动之前等待从 1 秒起倍增、上限 30 秒的间隔）、4.10（连续 5 次启动失败后停止
// 自动重启并上报 unavailable，直到下一次 probe；probe 之后按退避恢复启动，修复后恢复为 ready，计数清零）
func TestSupervisorBackoffAndStopUntilProbe(t *testing.T) {
	r := supTestNewRig(t, &fakeacp.Scenario{Quiet: true, Faults: []fakeacp.Fault{{Method: MethodInitialize, Exit: fakeacp.Int(3)}}})

	// 第 1 次启动不等待；之后依次等待 1、2、4、8 秒。
	for i, wait := range []time.Duration{0, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second} {
		errc := r.connAsync()
		if wait > 0 {
			supTestAwaitTimer(t, r.clock, wait)
			r.clock.Advance(wait)
		}
		if err := supTestRecv(t, errc, fmt.Sprintf("第 %d 次启动", i+1)); !errors.Is(err, errExitedBeforeInit) {
			t.Fatalf("第 %d 次启动应失败：%v", i+1, err)
		}
	}
	rep := r.sup.Report()
	supTestWantState(t, rep, DiagStateUnavailable, DiagCodeRuntimeUnavailable)
	if !strings.Contains(rep.Diagnostic.Summary, "连续 5 次启动失败") {
		t.Errorf("summary 应说明连续 5 次启动失败：%q", rep.Diagnostic.Summary)
	}

	// 停止期间需要 Kiro CLI 的请求立即失败，不启动进程，也不计时。
	_, _, err := r.sup.Conn(supTestContext(t))
	if !errors.Is(err, ErrRestartStopped) {
		t.Fatalf("停止自动重启后 Conn 应立即返回 ErrRestartStopped：%v", err)
	}
	supTestWantUnavailable(t, r, err)
	time.Sleep(100 * time.Millisecond)
	if p := r.clock.Pending(); len(p) != 0 {
		t.Errorf("停止自动重启后不应计时：%v", p)
	}
	if n := len(r.acpStarts()); n != 5 {
		t.Fatalf("应启动 5 次，实际 %d 次", n)
	}

	// 下一次 probe 恢复启动：间隔继续倍增到 16 秒，之后不超过 30 秒；每次失败后再次停止，直到下一次 probe。
	for i, wait := range []time.Duration{16 * time.Second, 30 * time.Second} {
		supTestWantState(t, r.sup.Probe(), DiagStateConnecting, DiagCodeRuntimeConnecting)
		errc := r.connAsync() // 加入 probe 发起的启动
		supTestAwaitTimer(t, r.clock, wait)
		r.clock.Advance(wait)
		if err := supTestRecv(t, errc, fmt.Sprintf("probe 之后的第 %d 次启动", i+1)); !errors.Is(err, errExitedBeforeInit) {
			t.Fatalf("probe 之后的第 %d 次启动应失败：%v", i+1, err)
		}
		if _, _, err := r.sup.Conn(supTestContext(t)); !errors.Is(err, ErrRestartStopped) {
			t.Fatalf("probe 之后再次失败应重新停止：%v", err)
		}
	}

	// 修复之后重新检查：启动成功，诊断恢复为 ready。
	r.writeScenario(&fakeacp.Scenario{Quiet: true})
	r.sup.Probe()
	errc := r.connAsync()
	supTestAwaitTimer(t, r.clock, DefaultBackoffMax)
	r.clock.Advance(DefaultBackoffMax)
	if err := supTestRecv(t, errc, "修复后的启动"); err != nil {
		t.Fatalf("修复后的启动失败：%v", err)
	}
	supTestEventually(t, func() bool { return r.sup.Report().Available }, "修复后恢复为 ready")
	if n := len(r.acpStarts()); n != 8 {
		t.Errorf("共应启动 8 次，实际 %d 次", n)
	}
	if n := supTestBackoffFailures(r); n != 0 {
		t.Errorf("启动成功后连续失败计数应清零，实际 %d", n)
	}
}

// supTestBackoffFailures 返回连续启动失败的次数。
func supTestBackoffFailures(r *supTestRig) int {
	r.sup.mu.Lock()
	defer r.sup.mu.Unlock()
	return r.sup.din.StartFailures
}

// 覆盖：需求 4.9（重试间隔从 1 秒起倍增，上限 30 秒；没有失败时不等待）
func TestSupervisorBackoffDelays(t *testing.T) {
	want := []time.Duration{0, 1, 2, 4, 8, 16, 30, 30, 30}
	for failures, w := range want {
		if got := supBackoff(failures, DefaultBackoffBase, DefaultBackoffMax); got != w*time.Second {
			t.Errorf("连续 %d 次失败后等待 %v，期望 %v", failures, got, w*time.Second)
		}
	}
	if got := supBackoff(1000, DefaultBackoffBase, DefaultBackoffMax); got != DefaultBackoffMax {
		t.Errorf("大量失败后等待 %v，期望不超过上限 %v", got, DefaultBackoffMax)
	}
	if got := supBackoff(3, 100*time.Millisecond, 250*time.Millisecond); got != 250*time.Millisecond {
		t.Errorf("自定义参数时等待 %v，期望 250ms", got)
	}
	s := NewSupervisor(SupervisorConfig{Logger: redact.NewLogger(&supTestLogBuf{}, redact.New())})
	defer s.Close()
	if s.initTimeout != 30*time.Second || s.backoffBase != time.Second || s.backoffMax != 30*time.Second ||
		s.maxFailures != 5 || s.closeTimeout != 5*time.Second || s.clientVersion != "0.0.0" {
		t.Errorf("默认配置 = %v %v %v %d %v %q", s.initTimeout, s.backoffBase, s.backoffMax, s.maxFailures, s.closeTimeout, s.clientVersion)
	}
}

// 覆盖：需求 4.8（进程意外退出时挂起的 session/prompt 以 ErrConnClosed 结束，OnExit 收到意外退出的通知）、4.9（之后有
// 请求需要 Kiro CLI 时重启；probe 也算，在后台启动并立即返回；进程初始化过，不计为启动失败，不等待退避）、4.11（重启后
// 不重发未完成 Turn 的 prompt）
func TestSupervisorUnexpectedExitNoResend(t *testing.T) {
	r := supTestNewRig(t, &fakeacp.Scenario{Quiet: true, Prompt: fakeacp.PromptSpec{Default: &fakeacp.TurnSpec{
		Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "处理中"}, {Type: fakeacp.StepExit, Code: 3}},
	}}})
	ctx := supTestContext(t)
	client := NewACPClient(r.sup, ClientOptions{Logger: r.log})
	cfg, err := client.SessionNew(ctx, NewSessionParams{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("SessionNew 失败：%v", err)
	}
	h, err := client.Prompt(ctx, cfg.SessionID, []ContentBlock{TextBlock("执行任务")})
	if err != nil {
		t.Fatalf("Prompt 失败：%v", err)
	}
	if _, err := h.Wait(ctx); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("进程退出后进行中的 prompt 应以 ErrConnClosed 结束：%v", err)
	}
	e := r.nextExit()
	if e.Generation != 1 || !e.Initialized || !e.Unexpected || e.ExitCode != 3 || e.Conn == nil || e.Conn.Err() == nil {
		t.Errorf("退出通知 = %+v，期望第 1 个已初始化进程以退出码 3 意外退出，连接已关闭", e)
	}
	if _, _, ok := r.sup.Current(); ok {
		t.Errorf("进程退出后 Current 不应返回连接")
	}
	supTestWantState(t, r.sup.Report(), DiagStateConnecting, DiagCodeRuntimeConnecting)

	start := time.Now()
	rep := r.sup.Probe()
	if d := time.Since(start); d > time.Second {
		t.Errorf("probe 应立即返回，耗时 %v", d)
	}
	if rep.Available {
		t.Errorf("重启完成之前 probe 不应报告可用")
	}
	supTestEventually(t, func() bool { _, _, ok := r.sup.Current(); return ok }, "probe 在后台重启进程")
	if _, err := client.SessionList(ctx); err != nil {
		t.Fatalf("重启后 SessionList 失败：%v", err)
	}

	l := r.recordLog()
	starts := r.acpStarts()
	if len(starts) != 2 {
		t.Fatalf("应启动 2 个进程，实际 %d 个", len(starts))
	}
	if n := l.Count(MethodSessionPrompt); n != 1 {
		t.Errorf("重启后不应重发 prompt：共 %d 次", n)
	}
	if n := l.ForProc(starts[1].Proc).Count(MethodSessionPrompt); n != 0 {
		t.Errorf("新进程收到了 %d 次 session/prompt", n)
	}
	exits := l.ForProc(starts[0].Proc).Exits()
	if len(exits) != 1 || exits[0].Time.After(starts[1].Time) {
		t.Errorf("第二个进程应在第一个退出之后启动：退出 %+v，启动 %v", exits, starts[1].Time)
	}
}

// 覆盖：需求 4.2、4.8（进程退出的通知在下一个进程启动之前送达：回调中 Current 不再返回旧连接，回调返回之前不会启动
// 新进程）
func TestSupervisorExitCallbacksBeforeRestart(t *testing.T) {
	// 第二次 session/list 让 Fake 以退出码 4 退出（第一次是启动后确认连接的 session/list）。
	r := supTestNewRig(t, &fakeacp.Scenario{Quiet: true, Faults: []fakeacp.Fault{{Method: MethodSessionList, Skip: 1, Exit: fakeacp.Int(4)}}})
	ctx := supTestContext(t)
	entered := make(chan ProcessExit, 1)
	release := make(chan struct{})
	cancel := r.sup.OnExit(func(e ProcessExit) {
		if _, _, ok := r.sup.Current(); ok {
			t.Errorf("回调中 Current 不应返回已退出进程的连接")
		}
		entered <- e
		<-release
	})
	defer cancel()

	conn, _, err := r.sup.Conn(ctx)
	if err != nil {
		t.Fatalf("Conn 失败：%v", err)
	}
	supTestEventually(t, func() bool { return r.sup.Report().Available }, "诊断变为 ready")
	if err := conn.Call(ctx, MethodSessionList, map[string]any{}, nil); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("Fake 退出后调用应以 ErrConnClosed 结束：%v", err)
	}
	var e ProcessExit
	select {
	case e = <-entered:
	case <-time.After(supTestTimeout):
		t.Fatal("等待退出回调超时")
	}
	if !e.Initialized || !e.Unexpected || e.ExitCode != 4 {
		t.Errorf("退出通知 = %+v", e)
	}

	r.writeScenario(&fakeacp.Scenario{Quiet: true})
	errc := r.connAsync()
	time.Sleep(200 * time.Millisecond)
	if n := len(r.acpStarts()); n != 1 {
		t.Errorf("回调返回之前不应启动新进程，已启动 %d 个", n)
	}
	select {
	case err := <-errc:
		t.Fatalf("回调返回之前 Conn 不应返回：%v", err)
	default:
	}
	close(release)
	if err := supTestRecv(t, errc, "回调返回后的重启"); err != nil {
		t.Fatalf("重启失败：%v", err)
	}
	if n := len(r.acpStarts()); n != 2 {
		t.Errorf("回调返回后应启动第 2 个进程，实际共 %d 个", n)
	}
}

// 覆盖：需求 4.12（适配器先对 Active_Turn 发 session/cancel、对 Loaded_Session 发 session/close，这些请求在 Close 之前
// 照常发出；Close 关闭 stdin 后进程在 5 秒内结束；进程不响应 stdin 关闭时在期限内强制结束；之后不再启动进程）
func TestSupervisorCloseEndsProcess(t *testing.T) {
	t.Run("关闭 stdin 后退出", func(t *testing.T) {
		r := supTestNewRig(t, &fakeacp.Scenario{Quiet: true, Prompt: fakeacp.PromptSpec{Default: &fakeacp.TurnSpec{
			Hang: true, Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "处理中"}},
		}}})
		ctx := supTestContext(t)
		client := NewACPClient(r.sup, ClientOptions{Logger: r.log})
		cfg, err := client.SessionNew(ctx, NewSessionParams{Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("SessionNew 失败：%v", err)
		}
		sid := cfg.SessionID
		h, err := client.Prompt(ctx, sid, []ContentBlock{TextBlock("长任务")})
		if err != nil {
			t.Fatalf("Prompt 失败：%v", err)
		}
		select {
		case <-h.Acked():
		case <-time.After(supTestTimeout):
			t.Fatal("等待 prompt 受理超时")
		}

		// 模拟适配器的 Close（任务 17.2）：先取消 Active_Turn、关闭 Loaded_Session，再关闭 Supervisor。
		adapterClose := func() error {
			if err := client.Cancel(ctx, sid); err != nil {
				return err
			}
			if res, err := h.Wait(ctx); err != nil || res.StopReason != StopReasonCancelled {
				return fmt.Errorf("取消后 Turn = %+v, %v", res, err)
			}
			if err := client.SessionClose(ctx, sid); err != nil {
				return err
			}
			return r.sup.Close()
		}
		start := time.Now()
		if err := adapterClose(); err != nil {
			t.Fatalf("关闭失败：%v", err)
		}
		if d := time.Since(start); d > DefaultCloseTimeout {
			t.Errorf("关闭耗时 %v，超过 5 秒", d)
		}
		if e := r.nextExit(); !e.Initialized || e.Unexpected || e.ExitCode != 0 {
			t.Errorf("退出通知 = %+v，期望由插件结束、退出码 0", e)
		}
		l := r.recordLog()
		if n := len(l.NotificationsIn(MethodSessionCancel)); n != 1 {
			t.Errorf("session/cancel 应发送 1 次，实际 %d 次", n)
		}
		if n := l.Count(MethodSessionClose); n != 1 {
			t.Errorf("session/close 应调用 1 次，实际 %d 次", n)
		}
		if open := l.OpenSessions(); len(open) != 0 {
			t.Errorf("退出时仍打开的会话：%v", open)
		}
		if unpaired := l.UnpairedOpens(); len(unpaired) != 0 {
			t.Errorf("没有以 session/close 关闭的会话：%+v", unpaired)
		}
		if exits := l.Exits(); len(exits) != 1 || exits[0].ExitCode == nil || *exits[0].ExitCode != 0 {
			t.Errorf("进程应在 stdin 关闭后自行退出：%+v", exits)
		}
		if _, _, err := r.sup.Conn(ctx); !errors.Is(err, ErrSupervisorClosed) {
			t.Errorf("Close 之后 Conn 应返回 ErrSupervisorClosed：%v", err)
		}
		r.sup.Probe()
		time.Sleep(50 * time.Millisecond)
		if n := len(r.acpStarts()); n != 1 {
			t.Errorf("Close 之后不应再启动进程，共启动 %d 个", n)
		}
		if err := r.sup.Close(); err != nil {
			t.Errorf("重复 Close 应返回第一次的结果：%v", err)
		}
	})

	t.Run("启动中关闭", func(t *testing.T) {
		r := supTestNewRig(t, &fakeacp.Scenario{Quiet: true, Initialize: fakeacp.InitializeSpec{NoResponse: true}})
		errc := r.connAsync()
		supTestAwaitTimer(t, r.clock, DefaultInitTimeout)
		supTestEventually(t, func() bool { return r.recordLog().Count(MethodInitialize) == 1 }, "Fake 收到 initialize")
		if err := r.sup.Close(); err != nil {
			t.Fatalf("Close 失败：%v", err)
		}
		if err := supTestRecv(t, errc, "Close 之后 Conn 返回"); !errors.Is(err, ErrSupervisorClosed) {
			t.Errorf("进行中的启动应以 ErrSupervisorClosed 放弃：%v", err)
		}
		if e := r.nextExit(); e.Initialized || e.Unexpected {
			t.Errorf("退出通知 = %+v，期望未初始化、由插件结束", e)
		}
		if n := supTestBackoffFailures(r); n != 0 {
			t.Errorf("关闭不应计为启动失败，实际 %d 次", n)
		}
	})

	t.Run("不响应 stdin 关闭时强制结束", func(t *testing.T) {
		// 默认钩子的 Interrupt 在各平台上都不做任何事，进程一直运行到期限的 4/5 处被强制结束（Unix 的进程组句柄会在
		// 2/5 处以 SIGTERM 结束它）。
		configure, adopt := procConfigure, procAdopt
		procConfigure, procAdopt = procDefaultConfigure, procDefaultAdopt // 只验证计时；平台句柄由 TestProcCloseEndsCLIIgnoringStdin 覆盖
		t.Cleanup(func() { procConfigure, procAdopt = configure, adopt })
		r := supTestNewRig(t, &fakeacp.Scenario{Quiet: true, IgnoreStdinEOF: true})
		conn, _, err := r.sup.Conn(supTestContext(t))
		if err != nil {
			t.Fatalf("Conn 失败：%v", err)
		}
		begin := r.clock.Now()
		done := make(chan error, 1)
		go func() { done <- r.sup.Close() }()
		supTestAwaitTimer(t, r.clock, 2*time.Second) // 期限的 2/5：调用 Interrupt
		r.clock.Advance(2 * time.Second)
		supTestAwaitTimer(t, r.clock, 2*time.Second) // 期限的 4/5：强制结束
		select {
		case err := <-done:
			t.Fatalf("强制结束之前 Close 不应返回：%v", err)
		default:
		}
		r.clock.Advance(2 * time.Second)
		if err := supTestRecv(t, done, "强制结束后 Close 返回"); err != nil {
			t.Fatalf("Close 失败：%v", err)
		}
		if d := r.clock.Now().Sub(begin); d > DefaultCloseTimeout {
			t.Errorf("Close 用了 %v 的虚拟时间，超过 5 秒", d)
		}
		if e := r.nextExit(); !e.Initialized || e.Unexpected {
			t.Errorf("退出通知 = %+v，期望由插件结束", e)
		}
		if conn.Err() == nil {
			t.Errorf("进程结束后连接应已关闭")
		}
		if exits := r.recordLog().Exits(); len(exits) != 0 {
			t.Errorf("进程应被强制结束：%+v", exits)
		}
		logs := r.logs.String()
		if !strings.Contains(logs, string(procMsgInterruptWait)) || !strings.Contains(logs, string(supMsgForceKill)) {
			t.Errorf("期限的 2/5 处应记录继续等待（默认句柄不发信号），4/5 处记录强制结束：\n%s", logs)
		}
	})
}

// 覆盖：需求 3.5（尚未找到 kiro-cli 时每次 probe 都重新查找，安装后即恢复）、7.11（未安装时 probe 照常返回诊断，
// Available 为 false；未找到不算启动失败，不启动进程、不等待退避）
func TestSupervisorNotInstalled(t *testing.T) {
	r := supTestNewRig(t, &fakeacp.Scenario{Quiet: true})
	r.setEnv(EnvKiroCLI, "")
	rep := r.sup.Probe()
	supTestWantState(t, rep, DiagStateNotInstalled, DiagCodeProgramNotFound)
	_, _, err := r.sup.Conn(supTestContext(t))
	var le *LocateError
	if !errors.As(err, &le) || le.Code != LocateProgramNotFound {
		t.Fatalf("Conn 应返回 program_not_found：%v", err)
	}
	supTestWantUnavailable(t, r, err)
	if n := len(r.acpStarts()); n != 0 {
		t.Fatalf("未找到 kiro-cli 时不应启动进程，实际 %d 个", n)
	}
	if supTestBackoffFailures(r) != 0 {
		t.Errorf("未找到 kiro-cli 不应计为启动失败")
	}

	r.setEnv(EnvKiroCLI, r.exe)
	supTestWantState(t, r.sup.Probe(), DiagStateConnecting, DiagCodeRuntimeConnecting)
	supTestEventually(t, func() bool { return r.sup.Report().Available }, "安装后恢复为 ready")
}

// 覆盖：D12（StartInProgress 只在首次启动或进程退出后的重启已经开始、Initialize_Result 还没有到达时为 true：冷启动的
// 第一次 Probe 之后诊断为 connecting 且 facts.running 为 false，与退避等待的诊断相同，要靠它区分；启动失败后的退避等待
// 与之后的重试——即使重试的进程已经启动——都为 false；未找到 kiro-cli 与关闭之后为 false）、需求 7.2、7.14、4.9
func TestSupervisorStartInProgress(t *testing.T) {
	wantRunning := func(t *testing.T, rep DiagnosticReport, want bool) {
		t.Helper()
		if running, _ := rep.Diagnostic.Facts["running"].(bool); running != want {
			t.Errorf("facts.running = %v，期望 %v（诊断 %s：%s）", running, want, rep.Diagnostic.State, rep.Diagnostic.Summary)
		}
	}

	t.Run("冷启动与意外退出后的重启", func(t *testing.T) {
		// initialize 延迟 300 毫秒，留出检查启动中状态的时间；第二次 session/list 让 Fake 以退出码 4 退出（第一次是启动后
		// 确认连接的 session/list），模拟进程意外退出。
		r := supTestNewRig(t, &fakeacp.Scenario{
			Quiet:      true,
			Initialize: fakeacp.InitializeSpec{DelayMs: 300},
			Faults:     []fakeacp.Fault{{Method: MethodSessionList, Skip: 1, Exit: fakeacp.Int(4)}},
		})
		ctx := supTestContext(t)
		if r.sup.StartInProgress() {
			t.Fatal("还没有任何请求时不应有启动在进行")
		}
		rep := r.sup.Probe()
		supTestWantState(t, rep, DiagStateConnecting, DiagCodeRuntimeConnecting)
		wantRunning(t, rep, false)
		if !r.sup.StartInProgress() {
			t.Fatal("冷启动的 Probe 开始启动之后，到 Initialize_Result 到达之前应有启动在进行")
		}
		conn, _, err := r.sup.Conn(ctx)
		if err != nil {
			t.Fatalf("Conn 失败：%v", err)
		}
		if r.sup.StartInProgress() {
			t.Error("收到 Initialize_Result 之后启动已经结束")
		}
		supTestEventually(t, func() bool { return r.sup.Report().Available }, "诊断变为 ready")
		if r.sup.StartInProgress() {
			t.Error("就绪之后不应有启动在进行")
		}

		if err := conn.Call(ctx, MethodSessionList, map[string]any{}, nil); !errors.Is(err, ErrConnClosed) {
			t.Fatalf("Fake 退出后调用应以 ErrConnClosed 结束：%v", err)
		}
		if e := r.nextExit(); !e.Initialized || !e.Unexpected {
			t.Fatalf("退出通知 = %+v，期望已初始化的进程意外退出", e)
		}
		rep = r.sup.Probe()
		supTestWantState(t, rep, DiagStateConnecting, DiagCodeRuntimeConnecting)
		wantRunning(t, rep, false)
		if !r.sup.StartInProgress() {
			t.Fatal("进程意外退出后，Probe 开始的重启应算启动在进行")
		}
		if _, _, err := r.sup.Conn(ctx); err != nil {
			t.Fatalf("重启失败：%v", err)
		}
		if r.sup.StartInProgress() {
			t.Error("重启收到 Initialize_Result 之后启动已经结束")
		}
	})

	t.Run("启动失败后的退避等待与重试", func(t *testing.T) {
		r := supTestNewRig(t, &fakeacp.Scenario{Quiet: true, Faults: []fakeacp.Fault{{Method: MethodInitialize, Exit: fakeacp.Int(3)}}})
		if err := supTestRecv(t, r.connAsync(), "第 1 次启动"); !errors.Is(err, errExitedBeforeInit) {
			t.Fatalf("第 1 次启动应失败：%v", err)
		}
		if r.sup.StartInProgress() {
			t.Error("启动失败之后没有启动在进行")
		}

		// 重试之前先等待 1 秒的退避间隔：诊断与冷启动刚开始时一样是 connecting 且 facts.running 为 false。
		rep := r.sup.Probe()
		supTestWantState(t, rep, DiagStateConnecting, DiagCodeRuntimeConnecting)
		wantRunning(t, rep, false)
		supTestAwaitTimer(t, r.clock, time.Second)
		if r.sup.StartInProgress() {
			t.Error("启动失败后的退避等待不算启动在进行")
		}

		// 退避结束后的重试：进程已经启动、一直等不到 Initialize_Result，仍不算（此前有启动失败）。
		r.writeScenario(&fakeacp.Scenario{Quiet: true, Initialize: fakeacp.InitializeSpec{NoResponse: true}})
		errc := r.connAsync()
		r.clock.Advance(time.Second)
		supTestAwaitTimer(t, r.clock, DefaultInitTimeout)
		rep = r.sup.Report()
		supTestWantState(t, rep, DiagStateConnecting, DiagCodeRuntimeConnecting)
		wantRunning(t, rep, true)
		if r.sup.StartInProgress() {
			t.Error("启动失败之后的重试不算启动在进行，即使重试的进程已经启动")
		}
		r.clock.Advance(DefaultInitTimeout)
		if err := supTestRecv(t, errc, "重试"); !errors.Is(err, errInitTimeout) {
			t.Fatalf("重试应因初始化超时失败：%v", err)
		}
		if r.sup.StartInProgress() {
			t.Error("重试失败之后没有启动在进行")
		}
	})

	t.Run("未找到 kiro-cli", func(t *testing.T) {
		r := supTestNewRig(t, &fakeacp.Scenario{Quiet: true})
		r.setEnv(EnvKiroCLI, "")
		supTestWantState(t, r.sup.Probe(), DiagStateNotInstalled, DiagCodeProgramNotFound)
		if r.sup.StartInProgress() {
			t.Error("未找到 kiro-cli 时不会启动，不应有启动在进行")
		}
	})

	t.Run("关闭之后", func(t *testing.T) {
		r := supTestNewRig(t, &fakeacp.Scenario{Quiet: true, Initialize: fakeacp.InitializeSpec{NoResponse: true}})
		r.sup.Probe()
		supTestAwaitTimer(t, r.clock, DefaultInitTimeout)
		if !r.sup.StartInProgress() {
			t.Fatal("等待 Initialize_Result 期间应有启动在进行")
		}
		if err := r.sup.Close(); err != nil {
			t.Fatalf("Close 失败：%v", err)
		}
		if r.sup.StartInProgress() {
			t.Error("Close 之后不应有启动在进行")
		}
		r.sup.Probe()
		if r.sup.StartInProgress() {
			t.Error("Close 之后的 Probe 不再启动进程，不应有启动在进行")
		}
	})
}
