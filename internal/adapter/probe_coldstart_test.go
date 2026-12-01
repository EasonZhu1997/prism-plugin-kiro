package adapter

// 本文件测试 probe.go 的冷启动等待（任务 17.2，D12）：首次启动或重启正在进行时，probe 在注入的时钟上约每 100 毫秒重新取
// 一次诊断快照，至多等待 5 秒；ready、硬失败与启动失败后的退避等待立即返回；并发的 probe 共用同一次等待；adapter.close
// 立即结束等待；总上限仍是 10 秒。假 Prober 按 ManualClock 上经过的虚拟时间切换快照，并像 kiro.Supervisor 一样实现
// StartInProgress。共用的辅助在 probe_capability_test.go，本文件的辅助以 probeTest 开头。

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// probeTestAllCaps 是 Initialize_Result 声明了全部必需能力时的 RequiredCapabilities。
var probeTestAllCaps = kiro.RequiredCapabilities{LoadSession: true, SessionList: true, SessionClose: true}

// 冷启动依次经过的诊断快照（与 kiro.Supervisor 在各阶段报告的一致）。
var (
	// probeTestNotSpawned：Probe 刚开始启动，kiro-cli 进程还没有启动（connecting，facts.running 为 false）。
	probeTestNotSpawned = harnessReport(kiro.DiagnosticInput{Version: harnessKiroVersion})
	// probeTestSpawned：kiro-cli 已启动，正在等待 Initialize_Result（connecting，facts.running 为 true）。
	probeTestSpawned = harnessReport(kiro.DiagnosticInput{Version: harnessKiroVersion, Phase: kiro.ProcessStarting})
	// probeTestListing：已初始化，确认连接的 session/list 还没有完成（connecting，facts.transport_reachable 为 true）。
	probeTestListing = harnessReport(kiro.DiagnosticInput{Version: harnessKiroVersion, Phase: kiro.ProcessInitialized,
		Capabilities: probeTestAllCaps})
	// probeTestBackoff：启动失败后的退避等待（connecting，facts.running 为 false，与 probeTestNotSpawned 只差文字）。
	probeTestBackoff = harnessReport(kiro.DiagnosticInput{Version: harnessKiroVersion, StartFailures: 1,
		LastStartFailure: kiro.StartFailureExited})
)

// probeTestPhase 是 probeTestStartProber 时间线上的一段：从虚拟时间 at 起，Probe 返回 report，StartInProgress 返回
// starting。
type probeTestPhase struct {
	at       time.Duration
	report   kiro.DiagnosticReport
	starting bool
}

// probeTestStartProber 是实现了 probeStartReporter 的假 Prober，相当于 kiro.Supervisor：按 clock 上从构造起经过的虚拟
// 时间取时间线中最后一个已经开始的段，并记录每次 Probe 时经过的虚拟时间。
type probeTestStartProber struct {
	clock  *kiro.ManualClock
	origin time.Time
	phases []probeTestPhase // 按 at 升序，第一段的 at 为 0

	mu    sync.Mutex
	calls []time.Duration
}

func probeTestNewStartProber(clock *kiro.ManualClock, phases ...probeTestPhase) *probeTestStartProber {
	return &probeTestStartProber{clock: clock, origin: clock.Now(), phases: phases}
}

func (p *probeTestStartProber) current() (probeTestPhase, time.Duration) {
	elapsed := p.clock.Now().Sub(p.origin)
	cur := p.phases[0]
	for _, ph := range p.phases[1:] {
		if ph.at > elapsed {
			break
		}
		cur = ph
	}
	return cur, elapsed
}

func (p *probeTestStartProber) Probe() kiro.DiagnosticReport {
	ph, elapsed := p.current()
	p.mu.Lock()
	p.calls = append(p.calls, elapsed)
	p.mu.Unlock()
	return harnessCloneReport(ph.report)
}

func (p *probeTestStartProber) StartInProgress() bool {
	ph, _ := p.current()
	return ph.starting
}

// callTimes 返回每次 Probe 时经过的虚拟时间。
func (p *probeTestStartProber) callTimes() []time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.calls)
}

// probeTestStartAdapter 返回以 p 为 Prober、以 clock 计时的 Adapter 与插件日志；config 不为 nil 时在 New 之前修改 Config。
func probeTestStartAdapter(t *testing.T, clock *kiro.ManualClock, p Prober, config func(*Config)) (*Adapter, *harnessLogBuf) {
	t.Helper()
	return probeTestAdapter(t, probeTestDeps{prober: p, clock: clock, config: config})
}

// probeTestDrive 让虚拟时间流逝：每当 clock 上至少有 timers 个待触发的计时器（各 probe 的 10 秒期限，加上冷启动等待
// 已经建立的轮询计时器），就把 clock 推进 step，直到 ch 有结果。返回结果与期间推进的虚拟时间；超过 harnessTimeout 时
// 测试失败。
func probeTestDrive(t *testing.T, clock *kiro.ManualClock, timers int, step time.Duration, ch <-chan probeTestResult) (probeTestResult, time.Duration) {
	t.Helper()
	start := clock.Now()
	deadline := time.Now().Add(harnessTimeout)
	for {
		select {
		case r := <-ch:
			return r, clock.Now().Sub(start)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 probe 返回超时：已推进 %v，待触发的计时器为 %v", clock.Now().Sub(start), clock.Pending())
		}
		if len(clock.Pending()) >= timers {
			clock.Advance(step)
			continue
		}
		time.Sleep(time.Millisecond)
	}
}

// probeTestEvery 返回 0、step、2·step……直到 last（含）的时刻，即每 step 轮询一次时各次 Probe 的虚拟时间。
func probeTestEvery(step, last time.Duration) []time.Duration {
	var out []time.Duration
	for d := time.Duration(0); d <= last; d += step {
		out = append(out, d)
	}
	return out
}

// probeTestHasLog 报告日志中是否有含 msg 的行。
func probeTestHasLog(logs *harnessLogBuf, msg string) bool {
	return slices.ContainsFunc(logs.lines(), func(line string) bool { return strings.Contains(line, msg) })
}

// 覆盖：D12（冷启动在 5 秒内就绪时，probe 依次等过“还没有启动进程”“等待 Initialize_Result”“等待确认连接的
// session/list”三个阶段，在注入的时钟上每 100 毫秒重新取一次快照，就绪后返回 ready）、需求 7.1、7.2、7.3
func TestProbeColdStartBecomesReady(t *testing.T) {
	clock := kiro.NewManualClock(time.Time{})
	p := probeTestNewStartProber(clock,
		probeTestPhase{at: 0, report: probeTestNotSpawned, starting: true},
		probeTestPhase{at: 200 * time.Millisecond, report: probeTestSpawned, starting: true},
		// 已初始化之后 kiro.Supervisor 没有进行中的启动，StartInProgress 为 false，等待靠 facts.running 继续。
		probeTestPhase{at: 2400 * time.Millisecond, report: probeTestListing, starting: false},
		probeTestPhase{at: 2450 * time.Millisecond, report: harnessReadyReport(), starting: false},
	)
	a, logs := probeTestStartAdapter(t, clock, p, nil)

	ch := probeTestProbeAsync(a)
	probeTestAwaitTimers(t, clock, 2)
	if pending := clock.Pending(); !slices.Equal(pending, []time.Duration{probeColdStartPoll, DefaultProbeTimeout}) {
		t.Fatalf("冷启动等待应在注入的时钟上每 100 毫秒轮询一次，probe 的期限仍为 10 秒，实际待触发的计时器为 %v", pending)
	}
	r, elapsed := probeTestDrive(t, clock, 2, probeColdStartPoll, ch)
	if r.err != nil {
		t.Fatalf("probe 返回错误：%v", r.err)
	}
	if !r.capability.Available || r.capability.Diagnostics.State != kiro.DiagStateReady {
		t.Fatalf("冷启动在 5 秒内就绪时 probe 应返回 ready，实际为 %v、%+v", r.capability.Available, r.capability.Diagnostics)
	}
	probeTestCheckDiagnostic(t, r.capability)
	if elapsed != 2500*time.Millisecond {
		t.Errorf("probe 应在就绪后的第一次轮询（2.5 秒）返回，实际在 %v", elapsed)
	}
	if got, want := p.callTimes(), probeTestEvery(probeColdStartPoll, 2500*time.Millisecond); !slices.Equal(got, want) {
		t.Errorf("等待期间应每 100 毫秒取一次快照：实际取快照的时刻为 %v", got)
	}
	if !probeTestHasLog(logs, string(probeMsgStartSettled)) {
		t.Errorf("等到启动结果时应记录中文日志，实际日志为 %q", logs.lines())
	}
	if pending := clock.Pending(); len(pending) != 0 {
		t.Errorf("probe 返回之后不应留下计时器：%v", pending)
	}
}

// 覆盖：D12（冷启动超过 5 秒仍未就绪时，probe 在等满 5 秒时返回 connecting：最后一次快照恰好取在 5 秒处，之前不返回；
// 之后的 probe 重新开始等待，就绪后返回 ready）、需求 7.1、7.2、7.8、7.9
func TestProbeColdStartTimeout(t *testing.T) {
	clock := kiro.NewManualClock(time.Time{})
	p := probeTestNewStartProber(clock,
		probeTestPhase{at: 0, report: probeTestSpawned, starting: true},
		probeTestPhase{at: 6 * time.Second, report: harnessReadyReport()},
	)
	a, logs := probeTestStartAdapter(t, clock, p, nil)

	r, elapsed := probeTestDrive(t, clock, 2, probeColdStartPoll, probeTestProbeAsync(a))
	if r.err != nil {
		t.Fatalf("probe 返回错误：%v", r.err)
	}
	d := r.capability.Diagnostics
	if r.capability.Available || d == nil || d.State != kiro.DiagStateConnecting || d.Code != kiro.DiagCodeRuntimeConnecting {
		t.Fatalf("冷启动超过 5 秒时 probe 应返回 connecting，实际为 %v、%+v", r.capability.Available, d)
	}
	if !reflect.DeepEqual(*d, probeTestSpawned.Diagnostic) {
		t.Errorf("返回的诊断应原样取自最后一次快照：\n实际 %+v\n应为 %+v", *d, probeTestSpawned.Diagnostic)
	}
	probeTestCheckDiagnostic(t, r.capability)
	if elapsed != DefaultProbeColdStartWait {
		t.Errorf("probe 应在等满 5 秒时返回，实际在 %v", elapsed)
	}
	if got, want := p.callTimes(), probeTestEvery(probeColdStartPoll, DefaultProbeColdStartWait); !slices.Equal(got, want) {
		t.Errorf("应每 100 毫秒取一次快照，最后一次在 5 秒处：实际取快照的时刻为 %v", got)
	}
	if !probeTestHasLog(logs, string(probeMsgStartTimeout)) {
		t.Errorf("等满 5 秒仍未就绪时应记录中文日志，实际日志为 %q", logs.lines())
	}

	// 用户重新检查：新的 probe 重新开始等待，6 秒时就绪，等了 1 秒。
	r, elapsed = probeTestDrive(t, clock, 2, probeColdStartPoll, probeTestProbeAsync(a))
	if r.err != nil || !r.capability.Available {
		t.Fatalf("重新检查的 probe 应等到 ready，实际为 %v、%+v", r.err, r.capability.Diagnostics)
	}
	if elapsed != time.Second {
		t.Errorf("重新检查的 probe 应在 6 秒处就绪时返回（等待 1 秒），实际等待 %v", elapsed)
	}
}

// 覆盖：D12（不处在启动阶段的快照立即返回，只取一次快照、不在注入的时钟上等待：ready；硬失败 not_installed、
// needs_configuration、incompatible、unavailable；启动失败后的退避等待——诊断为 connecting 且 facts.running 为 false，
// StartInProgress 为 false）、需求 7.14、7.1、7.11
func TestProbeColdStartImmediate(t *testing.T) {
	cases := []struct {
		name        string
		report      kiro.DiagnosticReport
		state, code string
	}{
		{"ready", harnessReadyReport(), kiro.DiagStateReady, kiro.DiagCodeReady},
		{"未安装", harnessReport(kiro.DiagnosticInput{LocateErr: &kiro.LocateError{Code: kiro.LocateProgramNotFound}}),
			kiro.DiagStateNotInstalled, kiro.DiagCodeProgramNotFound},
		{"需要登录", harnessReport(kiro.DiagnosticInput{Version: harnessKiroVersion, Phase: kiro.ProcessInitialized,
			Capabilities: probeTestAllCaps, AuthRequired: true}), kiro.DiagStateNeedsConfiguration, kiro.DiagCodeAuthRequired},
		{"版本不兼容", harnessReport(kiro.DiagnosticInput{Version: harnessKiroVersion, Phase: kiro.ProcessInitialized,
			Capabilities: kiro.RequiredCapabilities{LoadSession: true, SessionList: true}}),
			kiro.DiagStateIncompatible, kiro.DiagCodeCapabilityMissing},
		{"停止自动重启", harnessReport(kiro.DiagnosticInput{Version: harnessKiroVersion, StartFailures: 5,
			LastStartFailure: kiro.StartFailureExited, RestartStopped: true}),
			kiro.DiagStateUnavailable, kiro.DiagCodeRuntimeUnavailable},
		{"启动失败后的退避等待", probeTestBackoff, kiro.DiagStateConnecting, kiro.DiagCodeRuntimeConnecting},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if running, _ := c.report.Diagnostic.Facts[probeFactRunning].(bool); c.state == kiro.DiagStateConnecting && running {
				t.Fatal("用例应是进程不在运行的 connecting 快照")
			}
			clock := kiro.NewManualClock(time.Time{})
			p := probeTestNewStartProber(clock, probeTestPhase{at: 0, report: c.report, starting: false})
			a, _ := probeTestStartAdapter(t, clock, p, nil)
			begin := clock.Now()
			// 不推进时钟：probe 若在等待就不会返回。
			r := probeTestReceive(t, probeTestProbeAsync(a), "probe 立即返回")
			if r.err != nil {
				t.Fatalf("probe 返回错误：%v", r.err)
			}
			if d := r.capability.Diagnostics; d == nil || d.State != c.state || d.Code != c.code {
				t.Fatalf("诊断应为 %s/%s，实际为 %+v", c.state, c.code, d)
			}
			probeTestCheckDiagnostic(t, r.capability)
			if got := p.callTimes(); len(got) != 1 {
				t.Errorf("不处在启动阶段时应只取一次快照，实际取了 %d 次", len(got))
			}
			if clock.Now() != begin || len(clock.Pending()) != 0 {
				t.Errorf("立即返回时不应在注入的时钟上等待，待触发的计时器为 %v", clock.Pending())
			}
		})
	}
}

// 覆盖：D12（并发的 probe 共用同一次冷启动等待：之后到达的 probe 加入进行中的等待，不另取快照，Prober 的调用次数不随
// probe 的个数增加；就绪后全部返回 ready）、需求 7.1
func TestProbeColdStartSharedWait(t *testing.T) {
	clock := kiro.NewManualClock(time.Time{})
	p := probeTestNewStartProber(clock,
		probeTestPhase{at: 0, report: probeTestNotSpawned, starting: true},
		probeTestPhase{at: 300 * time.Millisecond, report: harnessReadyReport()},
	)
	a, _ := probeTestStartAdapter(t, clock, p, nil)

	first := probeTestProbeAsync(a)
	probeTestAwaitTimers(t, clock, 2) // 第一个 probe 的 10 秒期限与轮询计时器
	later := []<-chan probeTestResult{probeTestProbeAsync(a), probeTestProbeAsync(a)}
	probeTestAwaitTimers(t, clock, 4) // 之后两个 probe 各自的 10 秒期限
	if n := len(p.callTimes()); n != 1 {
		t.Fatalf("之后到达的 probe 应加入进行中的等待，不另取快照，实际共取了 %d 次", n)
	}
	for range 3 {
		probeTestAwaitTimers(t, clock, 4)
		clock.Advance(probeColdStartPoll)
	}
	for i, ch := range append([]<-chan probeTestResult{first}, later...) {
		r := probeTestReceive(t, ch, "就绪后 probe 返回")
		if r.err != nil || !r.capability.Available {
			t.Errorf("第 %d 个 probe 应返回 ready，实际为 %v、%+v", i+1, r.err, r.capability.Diagnostics)
		}
	}
	if got, want := p.callTimes(), probeTestEvery(probeColdStartPoll, 300*time.Millisecond); !slices.Equal(got, want) {
		t.Errorf("三个 probe 应共用一次等待，每 100 毫秒只取一次快照：实际取快照的时刻为 %v", got)
	}
}

// 覆盖：D12、需求 4.12（adapter.close 立即结束冷启动等待：等待中的 probe 不推进时钟即返回最近一次的快照 connecting，
// 之后不再调用 Prober；关闭之后的 probe 不再等待）
func TestProbeColdStartEndedByClose(t *testing.T) {
	clock := kiro.NewManualClock(time.Time{})
	p := probeTestNewStartProber(clock, probeTestPhase{at: 0, report: probeTestSpawned, starting: true})
	a, _ := probeTestStartAdapter(t, clock, p, nil)

	ch := probeTestProbeAsync(a)
	probeTestAwaitTimers(t, clock, 2)
	probeTestNotReady(t, ch, "冷启动等待中的 probe ")
	if err := a.Close(context.Background()); err != nil {
		t.Fatalf("adapter.close 失败：%v", err)
	}
	r := probeTestReceive(t, ch, "adapter.close 之后 probe 返回")
	if r.err != nil || r.capability.Available || r.capability.Diagnostics.State != kiro.DiagStateConnecting {
		t.Fatalf("adapter.close 结束等待时 probe 应返回最近一次的快照 connecting，实际为 %v、%+v", r.err, r.capability.Diagnostics)
	}
	probeTestCheckDiagnostic(t, r.capability)
	if got := p.callTimes(); len(got) != 1 {
		t.Errorf("adapter.close 结束等待后不应再调用 Prober，实际取了 %d 次快照", len(got))
	}

	r = probeTestReceive(t, probeTestProbeAsync(a), "关闭之后的 probe 返回")
	if r.err != nil || r.capability.Diagnostics.State != kiro.DiagStateConnecting {
		t.Errorf("关闭之后的 probe 仍应成功返回快照，实际为 %v、%+v", r.err, r.capability.Diagnostics)
	}
	if got := p.callTimes(); len(got) != 2 {
		t.Errorf("关闭之后的 probe 应只取一次快照、不再等待，实际共取了 %d 次", len(got))
	}
	if clock.Now() != p.origin {
		t.Errorf("整个过程不应推进时钟，实际推进了 %v", clock.Now().Sub(p.origin))
	}
}

// 覆盖：D12、需求 7.1（总上限仍是 10 秒：冷启动等待被配置得比 ProbeTimeout 长时，probe 在 10 秒的期限处返回等待中最近
// 一次的快照 connecting，而不是“检查超时”的诊断；等待在后台继续，之后的 probe 加入它）
func TestProbeColdStartCappedByProbeTimeout(t *testing.T) {
	clock := kiro.NewManualClock(time.Time{})
	p := probeTestNewStartProber(clock, probeTestPhase{at: 0, report: probeTestSpawned, starting: true})
	a, logs := probeTestStartAdapter(t, clock, p, func(c *Config) { c.ProbeColdStartWait = 30 * time.Second })
	if a.probeColdStartWait != 30*time.Second {
		t.Fatalf("Config.ProbeColdStartWait 应原样生效，实际为 %v", a.probeColdStartWait)
	}

	ch := probeTestProbeAsync(a)
	probeTestAwaitTimers(t, clock, 2)
	clock.Advance(DefaultProbeTimeout - time.Millisecond)
	probeTestNotReady(t, ch, "10 秒的期限到达之前 probe ")
	clock.Advance(time.Millisecond)
	r := probeTestReceive(t, ch, "10 秒的期限到达后 probe 返回")
	if r.err != nil || r.capability.Available || r.capability.Diagnostics.State != kiro.DiagStateConnecting {
		t.Fatalf("期限到达时应返回等待中最近一次的快照 connecting，实际为 %v、%+v", r.err, r.capability.Diagnostics)
	}
	if probeTestHasLog(logs, string(probeMsgTimeout)) {
		t.Error("Prober 一直正常返回，不应记录检查超时的日志")
	}

	probeTestAwaitTimers(t, clock, 1) // 等待仍在进行：轮询计时器已经重新建立
	calls := len(p.callTimes())
	second := probeTestProbeAsync(a)
	probeTestAwaitTimers(t, clock, 2) // 轮询计时器与第二个 probe 的 10 秒期限
	if n := len(p.callTimes()); n != calls {
		t.Errorf("等待仍在进行时之后的 probe 应加入它，不另取快照：取快照的次数从 %d 变为 %d", calls, n)
	}
	if err := a.Close(context.Background()); err != nil {
		t.Fatalf("adapter.close 失败：%v", err)
	}
	if r := probeTestReceive(t, second, "adapter.close 之后第二个 probe 返回"); r.err != nil || r.capability.Diagnostics.State != kiro.DiagStateConnecting {
		t.Errorf("第二个 probe 应返回 connecting，实际为 %v、%+v", r.err, r.capability.Diagnostics)
	}
}

// 覆盖：D12（ProbeColdStartWait 的零值取默认值 5 秒，小于 ProbeTimeout 的 10 秒）、需求 7.2、7.1
func TestProbeColdStartWaitDefault(t *testing.T) {
	h := harnessNew(t, nil, harnessNotStarted())
	if h.a.probeColdStartWait != 5*time.Second || DefaultProbeColdStartWait != 5*time.Second {
		t.Errorf("ProbeColdStartWait 的默认值应为 5 秒，实际为 %v（DefaultProbeColdStartWait 为 %v）", h.a.probeColdStartWait,
			DefaultProbeColdStartWait)
	}
	if h.a.probeColdStartWait >= h.a.probeTimeout {
		t.Errorf("冷启动等待（%v）应小于 probe 的上限（%v）", h.a.probeColdStartWait, h.a.probeTimeout)
	}
}
