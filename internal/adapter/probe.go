package adapter

// 本文件实现 adapter.probe、adapter.discover 与 adapter.close（任务 17.2；设计 Diagnostics Mapping、ACP Process
// Lifecycle、Hub 0.1.24 Integration Constraints 与 PluginBridge Method Map；需求 2.9、3.5、4.12、7.1–7.3、7.9–7.12）。
//
//   - Probe 只读诊断快照：调用 a.prober.Probe()（kiro.Supervisor.Probe：进程未运行时重新定位 kiro-cli 并在后台启动，
//     进程已初始化而诊断不是 ready 时在后台发起一次恢复用的 session/list，都不等待结果），把 Available、
//     UnavailableReason 与 Diagnostic 原样放进 Capability。Hub 在 send、interrupt、resolveApproval 等操作之前都先调用
//     probe，Available 为 false 时直接拒绝该操作，因此 probe 从不等待发送锁、进程启动或任何 ACP 响应。Prober.Probe 在
//     单独的 goroutine 中执行，同一时刻至多一个，期间到达的 probe 共用它的结果；它意外阻塞时 probe 至多等待
//     a.probeTimeout（默认 10 秒，需求 7.1），之后返回 unavailable 的诊断。Kiro CLI 未安装时同样返回成功响应
//     （Available 为 false，需求 7.11），从不返回错误。
//   - 能力标志是常量，与 pluginbridge-plugin.yaml 的 capabilities 逐项一致（需求 2.9、7.10，由 probe_capability_test.go
//     核对），不随 Available 变化；IntegrationMode 为 protocol-native。
//   - Discover 只看 a.client.Initialized()：当前 Kiro_ACP_Process 已返回 Initialize_Result（进程仍在运行、连接未关闭）
//     时 Verified 为 true（需求 7.12）。它不启动进程，也不调用 Prober。
//   - Close 依次执行 lifeCancel、closeSubscriptions（subscribe.go）、closeHistoryStreams（history.go）、sm.Close 与
//     closeProcess，整体不超过 probeCloseTimeout（5 秒，需求 4.12）；只执行一次，之后的调用返回第一次的结果。

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const (
	// probeSurface 是 Capability.VisibilitySurface 与 DiscoveryResult.Surface：插件经 Kiro CLI 的 ACP 接入本机 Kiro 会话。
	probeSurface = "kiro-cli-acp"
	// probeEndpoint 是 DiscoveryResult.Endpoint：插件独占的后台进程及其固定参数。只写命令名，不写定位到的可执行文件
	// 路径（其中可能含用户目录）。
	probeEndpoint = "kiro-cli acp --agent-engine=v3"

	// probeCloseTimeout 是 adapter.close 的总期限（需求 4.12），在注入的时钟上计时。
	probeCloseTimeout = 5 * time.Second
	// probeCloseSessionsTimeout 是其中关闭会话（sm.Close：以 cancelled 回复审批、session/cancel 与 session/close）的期限，
	// 其余时间留给 closeProcess。kiro.Supervisor.Close 关闭 stdin 后 kiro-cli 通常几十毫秒内退出，不退出时在它自己的
	// 5 秒期限的 4/5 处强制结束；关闭会话至多用 1 秒，强制结束因此也不晚于 adapter.close 开始后的 5 秒。
	probeCloseSessionsTimeout = time.Second
)

// 诊断 facts 的键，与 kiro.Diagnose 一致（需求 7.7）。
const (
	probeFactInstalled = "installed"
	probeFactRunning   = "running"
	probeFactTransport = "transport"
	probeFactReachable = "transport_reachable"
)

// 日志消息。
const (
	probeMsgTimeout       redact.Message = "Kiro CLI 状态检查超时，已返回不可用的诊断"
	probeMsgCloseSessions redact.Message = "关闭适配器时关闭 Kiro 会话出错"
	probeMsgCloseProcess  redact.Message = "关闭适配器时结束 Kiro CLI 进程出错"
	probeMsgClosed        redact.Message = "适配器已关闭"
)

// probeErrProcessTimeout 表示 closeProcess 没有在 adapter.close 的期限内返回；它在后台继续执行。
var probeErrProcessTimeout = errors.New("Kiro CLI 进程没有在期限内结束，插件会在后台继续结束它")

// probeTimeoutSummary 是 Prober 没有在期限内返回时诊断的 summary，也是 Capability.UnavailableReason（需求 7.9）。
const probeTimeoutSummary = "检查 Kiro CLI 状态超时，请稍后重新检查"

// probeState 是 probe、discover 与 close 的状态。
type probeState struct {
	mu sync.Mutex
	// inflight 是进行中的 Prober.Probe 调用，同一时刻至多一个；没有时为 nil。
	inflight *probeCall
	// last 是最近一次完成的诊断快照（副本，之后只读），Prober 超时时取其中的版本与 facts；还没有完成过时为 nil。
	last *kiro.DiagnosticReport

	// closeOnce 保证 Close 只执行一次，closeErr 是它的结果。
	closeOnce sync.Once
	closeErr  error
}

func newProbeState() *probeState { return &probeState{} }

// probeCall 是一次 Prober.Probe 调用。report 在 done 关闭之前写入，之后只读。
type probeCall struct {
	done   chan struct{}
	report kiro.DiagnosticReport
}

// call 返回进行中的 Prober.Probe 调用；没有时在新的 goroutine 中开始一次。
func (s *probeState) call(p Prober) *probeCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight != nil {
		return s.inflight
	}
	c := &probeCall{done: make(chan struct{})}
	s.inflight = c
	go s.run(p, c)
	return c
}

// run 执行一次 Prober.Probe，记下结果后关闭 c.done。
func (s *probeState) run(p Prober, c *probeCall) {
	rep := p.Probe()
	saved := probeCloneReport(rep)
	s.mu.Lock()
	c.report = rep
	s.last = &saved
	s.inflight = nil
	s.mu.Unlock()
	close(c.done)
}

// lastReport 返回最近一次完成的诊断快照（只读），没有时返回 nil。
func (s *probeState) lastReport() *kiro.DiagnosticReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// Probe 实现 adapter.probe（需求 7.1–7.3、7.9–7.11）：取得 Prober 的诊断快照并立即返回 Capability，上限
// a.probeTimeout；从不返回错误。
func (a *Adapter) Probe(ctx context.Context) (pluginbridge.Capability, error) {
	return probeCapability(a.probeSnapshot(ctx)), nil
}

// probeSnapshot 返回 Prober 的诊断快照：加入进行中的 Prober.Probe 调用，没有时开始一次。至多等待 a.probeTimeout
// （在注入的时钟上计时）；到期或 ctx 先结束时返回 probeTimeoutReport，Prober.Probe 在后台继续，之后的 probe 加入它。
func (a *Adapter) probeSnapshot(ctx context.Context) kiro.DiagnosticReport {
	c := a.probe.call(a.prober)
	select {
	case <-c.done:
		return c.report
	default:
	}
	wait, cancel := a.withTimeout(ctx, a.probeTimeout)
	defer cancel()
	select {
	case <-c.done:
		return c.report
	case <-wait.Done():
	}
	if deadlineExceeded(wait) {
		a.log.Warn(probeMsgTimeout, redact.Duration("timeout", a.probeTimeout))
	}
	return probeTimeoutReport(a.probe.lastReport(), a.probeTimeout)
}

// probeCapability 把诊断快照放进 Capability：Available、UnavailableReason 与 Diagnostic 原样取自 rep（Diagnostic 的
// Actions、Facts 与 Metadata 复制一份，多个 probe 共用同一快照时互不影响），能力标志是常量。
func probeCapability(rep kiro.DiagnosticReport) pluginbridge.Capability {
	diag := probeCloneReport(rep).Diagnostic
	return pluginbridge.Capability{
		PluginID:  PluginID,
		Available: rep.Available,
		// 以下能力标志与 pluginbridge-plugin.yaml 的 capabilities 逐项一致（需求 2.9、7.10）：插件实现的方法声明为 true；
		// readStatus、subscribePlugin 与 openManagedTerminal 不实现，声明为 false（见 adapter.go 的编译期断言）。
		NativeVisibleInput:         true,
		NativeVisibleOutput:        true,
		CanAttachSession:           true,
		CanStartSessionWithMessage: true,
		CanOpenDraft:               true,
		CanListSessions:            true,
		CanReadHistory:             true,
		CanInterrupt:               true,
		CanApproval:                true,
		CanForwardSync:             true,
		CanReverseSync:             true,
		CanPluginWideWatch:         false,
		CanWaitRun:                 true,
		CanReadStatus:              false,
		CanControlSession:          true,
		CanOpenManagedTerminal:     false,
		IntegrationMode:            pluginbridge.IntegrationModeProtocolNative,
		VisibilitySurface:          probeSurface,
		UnavailableReason:          rep.UnavailableReason,
		Diagnostics:                &diag,
	}
}

// probeTimeoutReport 返回 Prober 没有在期限 limit 内返回时的诊断：unavailable/runtime_unavailable，中文 summary 与
// detail，actions 为 recheck（需求 7.8）。actual_version 与 facts 中的 installed、running 取最近一次的快照 last（为
// nil 时 installed 与 running 为 false），transport_reachable 为 false。
func probeTimeoutReport(last *kiro.DiagnosticReport, limit time.Duration) kiro.DiagnosticReport {
	d := pluginbridge.Diagnostic{
		State:   kiro.DiagStateUnavailable,
		Code:    kiro.DiagCodeRuntimeUnavailable,
		Summary: probeTimeoutSummary,
		Detail: fmt.Sprintf("插件在 %s内没有取得 Kiro CLI 的运行状态，可能是查找 kiro-cli 时访问的目录响应缓慢。"+
			"请稍后重新检查；一直如此时，可以把环境变量 %s 设为 kiro-cli 可执行文件的完整路径，插件就不再在 PATH 中查找。",
			probeLimitText(limit), kiro.EnvKiroCLI),
		Component: kiro.DiagnosticComponent,
		Actions:   []string{kiro.DiagActionRecheck},
		Facts: map[string]any{
			probeFactInstalled: false,
			probeFactRunning:   false,
			probeFactTransport: kiro.DiagnosticTransport,
			probeFactReachable: false,
		},
	}
	if last != nil {
		d.ActualVersion = last.Diagnostic.ActualVersion
		for _, key := range []string{probeFactInstalled, probeFactRunning} {
			if v, ok := last.Diagnostic.Facts[key].(bool); ok {
				d.Facts[key] = v
			}
		}
	}
	return kiro.DiagnosticReport{Available: false, UnavailableReason: d.Summary, Diagnostic: d}
}

// probeLimitText 把期限写成说明中的文字，例如“10 秒”；不是整秒时用 time.Duration 的写法。
func probeLimitText(d time.Duration) string {
	if d > 0 && d%time.Second == 0 {
		return fmt.Sprintf("%d 秒", d/time.Second)
	}
	return d.String()
}

// probeCloneReport 返回 r 的副本，Diagnostic 的 Actions、Facts 与 Metadata 不与 r 共用。
func probeCloneReport(r kiro.DiagnosticReport) kiro.DiagnosticReport {
	r.Diagnostic.Actions = slices.Clone(r.Diagnostic.Actions)
	r.Diagnostic.Facts = maps.Clone(r.Diagnostic.Facts)
	r.Diagnostic.Metadata = maps.Clone(r.Diagnostic.Metadata)
	return r
}

// Discover 实现 adapter.discover（需求 7.12）：返回 PluginID、Surface、Endpoint 与中文 Detail。只在当前
// Kiro_ACP_Process 已返回 Initialize_Result（a.client.Initialized）时 Verified 为 true；否则 Detail 附上诊断快照的
// summary。不启动进程，也不调用 Prober。
func (a *Adapter) Discover(ctx context.Context) (pluginbridge.DiscoveryResult, error) {
	res := pluginbridge.DiscoveryResult{PluginID: PluginID, Surface: probeSurface, Endpoint: probeEndpoint}
	diag := a.client.Diagnostic()
	if _, ok := a.client.Initialized(); ok {
		res.Verified = true
		res.Detail = probeCLIName(diag.ActualVersion) + " 已通过 ACP（" + probeEndpoint + "）完成初始化"
	} else if summary := strings.TrimSpace(diag.Summary); summary != "" && diag.State != kiro.DiagStateReady {
		res.Detail = "Kiro CLI 尚未通过 ACP 完成初始化：" + summary
	} else {
		res.Detail = "Kiro CLI 尚未通过 ACP 完成初始化，插件会在需要时在后台启动它"
	}
	res.Detail = a.red.Text(res.Detail)
	return res, nil
}

// probeCLIName 返回带版本号的程序名，例如“Kiro CLI 3.7.0”；版本未知时为“Kiro CLI”。
func probeCLIName(version string) string {
	if v := strings.TrimSpace(version); v != "" {
		return kiro.DiagnosticComponent + " " + v
	}
	return kiro.DiagnosticComponent
}

// Close 实现 adapter.close（需求 4.12），stdin 关闭时 bridgeserver 同样调用它。依次：a.lifeCancel()（结束 waitForRun 的
// 等待、订阅轮询与历史流的实时推送）、a.closeSubscriptions()（subscribe.go）、a.closeHistoryStreams()（history.go）、
// a.sm.Close（以 cancelled 回复全部审批，对每个 Active_Turn 发 session/cancel，对每个 Loaded_Session 发
// session/close，至多 probeCloseSessionsTimeout），最后调用 a.closeProcess（不为 nil 时，结束 Kiro_ACP_Process）。
// 整体不超过 probeCloseTimeout（5 秒，在注入的时钟上计时）与 ctx 的期限：closeProcess 到期仍未返回时在后台继续，
// Close 返回说明超时的错误。可以重复调用（包括并发调用），之后的调用返回第一次的结果。
func (a *Adapter) Close(ctx context.Context) error {
	a.probe.closeOnce.Do(func() { a.probe.closeErr = a.probeShutdown(ctx) })
	return a.probe.closeErr
}

// probeShutdown 执行一次关闭（见 Close），返回给 Hub 的错误为中文。
func (a *Adapter) probeShutdown(parent context.Context) error {
	start := a.now()
	ctx, cancel := a.withTimeout(parent, probeCloseTimeout)
	defer cancel()

	a.lifeCancel()
	a.closeSubscriptions()
	a.closeHistoryStreams()

	sctx, scancel := a.withTimeout(ctx, probeCloseSessionsTimeout)
	sessErr := a.sm.Close(sctx)
	scancel()
	if sessErr != nil {
		a.log.Warn(probeMsgCloseSessions, errField(sessErr))
	}

	procErr := a.probeStopProcess(ctx)
	if procErr != nil {
		a.log.Warn(probeMsgCloseProcess, errField(procErr))
	}
	a.log.Info(probeMsgClosed, redact.Duration("elapsed", a.now().Sub(start)))
	return a.probeCloseError(sessErr, procErr)
}

// probeStopProcess 调用 a.closeProcess 并等待它返回，至多到 ctx 结束；到期时返回 probeErrProcessTimeout，closeProcess
// 在后台继续。closeProcess 为 nil 时直接返回 nil。
func (a *Adapter) probeStopProcess(ctx context.Context) error {
	if a.closeProcess == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- a.closeProcess() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return probeErrProcessTimeout
	}
}

// probeCloseError 把关闭会话与结束进程的错误合成一条中文错误（经脱敏并截断），两者都为 nil 时返回 nil。原始错误留在
// 错误链上。
func (a *Adapter) probeCloseError(sessErr, procErr error) error {
	var parts []string
	if sessErr != nil {
		parts = append(parts, "关闭 Kiro 会话时出错："+a.probeErrorText(sessErr))
	}
	if procErr != nil {
		parts = append(parts, "结束 Kiro CLI 进程时出错："+a.probeErrorText(procErr))
	}
	if len(parts) == 0 {
		return nil
	}
	return newHubError("", strings.Join(parts, "；"), errors.Join(sessErr, procErr))
}

// probeErrorText 返回 err 脱敏并截断后的单行说明（errors.Join 的换行改为分号）。
func (a *Adapter) probeErrorText(err error) string {
	text := strings.ReplaceAll(strings.TrimSpace(err.Error()), "\n", "；")
	return truncateText(a.red.Text(text), errorDetailRunes)
}
