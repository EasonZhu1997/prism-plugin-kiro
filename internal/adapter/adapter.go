package adapter

// 本文件定义 Adapter 与 Config（任务 17.1，设计 Components and Interfaces）。Adapter 实现 SDK 的
// RemoteConversationAdapter 与设计列出的可选接口，PluginBridge 方法按方法组分布在同目录的各文件中，文件归属与跨组
// 函数清单见 doc.go。骨架之后本文件的结构不再改动：各方法组的状态放在本组文件定义的类型中，由本组的 newXxxState
// 初始化，Adapter 只持有指向它们的字段；需要新的状态时改本组的类型，不改这里。
//
// 约定（各方法组都要遵守）：
//   - 并发：bridgeserver 并发调用 Adapter 的方法。每组只读写自己的状态、只用自己的锁；用到其他组的功能时调用对方文件
//     中的跨组函数，不直接访问对方的状态。持有本组的锁时不调用其他组的函数，也不调用会发出 ACP 请求的方法。
//   - 钩子：New 把 SessionManager 的五个钩子接到各组的处理函数（见 New）。钩子在每个会话自己的分发 goroutine 中按
//     顺序调用：处理函数必须很快返回，不发 ACP 请求，不等待同一会话的 Turn.Done（Turn 的收尾也在这个 goroutine 中）。
//   - 生命周期与期限：Hub 放弃请求时不通知插件，Turn 的跟踪、订阅轮询与历史流的实时推送不绑定请求 context，而是派生
//     自 a.life（adapter.close 时取消）。1 秒到 30 分钟的期限都在注入的 Clock 上计时（withTimeout、sleep），测试注入
//     kiro.ManualClock 推进虚拟时间。
//   - 日志：只写中文常量消息（redact.Message）与结构化字段，不写消息正文。带 session_id 字段的日志不得同时出现
//     session/new、session/load 或 session/close（字段值或错误文本）：真实冒烟按这种组合判断会话的打开与关闭，只有
//     kiro/client.go 写这种日志。记录错误用 errField。
//   - 错误：返回给 Hub 的错误一律经 errors.go 构造或映射。

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const (
	// PluginID 是 Manifest 的 id（设计 Key Design Decisions），也是 Adapter.ID 的返回值。
	PluginID = "kiro"
	// PluginVersion 是插件版本，必须与 pluginbridge-plugin.yaml 和 package.json 的 version 一致（任务 17.2 的测试核对）；
	// 入口（任务 27.1）把它作为 initialize 的 clientInfo.version（kiro.SupervisorConfig.ClientVersion）。
	PluginVersion = "0.1.0"
)

// Config 中各期限的默认值。
const (
	// DefaultResponseDeadline 是 Hub_Response_Deadline（需求 6.2）：waitForRun 以外的请求在它之前返回。send 等待
	// Prompt_Acknowledgement、加载会话、新建会话与 verifyVisibility 的读取都以它为上限。
	DefaultResponseDeadline = 28 * time.Second
	// DefaultWaitLimit 是每次 waitForRun 的等待上限（需求 14.11）：到期只结束这次等待，不取消 Kiro 中的 Turn。
	DefaultWaitLimit = 15 * time.Minute
	// DefaultPollInterval 是订阅的 session/list 轮询间隔（需求 13.6）。需求要求变化后 30 秒内推送，间隔取 25 秒，
	// 为 session/list 本身的耗时与推送留出余量。
	DefaultPollInterval = 25 * time.Second
	// DefaultProbeTimeout 是 adapter.probe 的上限（需求 7.1）。
	DefaultProbeTimeout = 10 * time.Second
	// DefaultProbeColdStartWait 是首次启动或重启正在进行时 adapter.probe 等待 Kiro CLI 就绪的上限（D12）。实测 kiro-cli
	// 的 initialize 约 0.9–2.6 秒返回，确认连接的 session/list 约几十毫秒；它小于 DefaultProbeTimeout。
	DefaultProbeColdStartWait = 5 * time.Second
	// DefaultInterruptTimeout 是 adapter.interrupt 的上限（需求 15.2）。
	DefaultInterruptTimeout = 2 * time.Second
	// DefaultDraftTTL 是草稿的有效期（需求 12.10）：创建超过它的草稿返回 draft_stale。
	DefaultDraftTTL = 30 * time.Minute
)

// Prober 是 adapter.probe 的诊断来源，由 kiro.Supervisor 实现；kiro.Client 接口没有 probe。测试注入假实现。
type Prober interface {
	// Probe 立即返回诊断快照（kiro.Supervisor.Probe）：进程未运行时重新定位 kiro-cli 并在后台启动，进程已初始化而诊断
	// 不是 ready 时在后台发起一次恢复用的 session/list，都不等待结果。返回值的 Available、UnavailableReason 与
	// Diagnostic 可以原样放进 Capability。
	Probe() kiro.DiagnosticReport
}

// 编译期确认 kiro.Supervisor 满足 Prober。
var _ Prober = (*kiro.Supervisor)(nil)

// Config 是 New 的参数。Client、Sessions 与 Prober 必填；其余字段为零值时使用默认值。
type Config struct {
	// Client 是 Kiro ACP 客户端（入口传 kiro.ACPClient，测试同样用它连接进程内的 Fake）。
	Client kiro.Client
	// Sessions 是会话状态（kiro.SessionManager），必须以同一个 Client 构造，且尚未打开任何会话：New 调用 SetHooks
	// 设置钩子，钩子必须在首个 session/new 或 session/load 之前就位。
	Sessions *kiro.SessionManager
	// Prober 提供 adapter.probe 的诊断快照（入口传 kiro.Supervisor）。
	Prober Prober
	// CloseProcess 在 adapter.close 的最后调用，在 5 秒内结束 Kiro_ACP_Process（入口传 kiro.Supervisor.Close，需求 4.12）；
	// 为 nil 时不调用。
	CloseProcess func() error
	// Clock 计时各类期限；nil 时用 kiro.SystemClock()。SessionManagerConfig.Now 应取同一个时钟的 Now。
	Clock kiro.Clock
	// Logger 写中文运行日志；nil 时用 redact.DefaultLogger()。
	Logger *redact.Logger
	// Redactor 脱敏外发文本（错误、事件与历史中的说明）；nil 时用 redact.Default()。
	Redactor *redact.Redactor

	// 以下期限可调，测试用来缩短等待；不大于 0 时取默认值。

	// ResponseDeadline 是 Hub_Response_Deadline，默认 DefaultResponseDeadline（28 秒）。
	ResponseDeadline time.Duration
	// WaitLimit 是每次 waitForRun 的等待上限，默认 DefaultWaitLimit（15 分钟）。
	WaitLimit time.Duration
	// PollInterval 是订阅的 session/list 轮询间隔，默认 DefaultPollInterval（25 秒）。
	PollInterval time.Duration
	// ProbeTimeout 是 adapter.probe 的上限，默认 DefaultProbeTimeout（10 秒）。
	ProbeTimeout time.Duration
	// ProbeColdStartWait 是首次启动或重启正在进行时 adapter.probe 等待 Kiro CLI 就绪的上限，默认
	// DefaultProbeColdStartWait（5 秒）；应小于 ProbeTimeout。
	ProbeColdStartWait time.Duration
	// InterruptTimeout 是 adapter.interrupt 的上限，默认 DefaultInterruptTimeout（2 秒）。
	InterruptTimeout time.Duration
	// DraftTTL 是草稿的有效期，默认 DefaultDraftTTL（30 分钟）。
	DraftTTL time.Duration
	// TurnRetention 是终态事件的保留时长，应与 SessionManagerConfig.TurnRetention 相同；默认 kiro.DefaultTurnRetention
	// （30 分钟，需求 14.8）。
	TurnRetention time.Duration
	// HistoryPageLimit 是 _kiro/session/history 每页的 limit，应与 SessionManagerConfig.ReplayLimit 相同（设计 History
	// Reading：两者取同一常量）；默认 kiro.DefaultReplayLimit（200）。测试调小它来触发向前翻页。
	HistoryPageLimit int
}

// Adapter 实现 PluginBridge v4 的全部适配器方法（设计 PluginBridge Method Map），并发安全。用 New 构造。
type Adapter struct {
	client       kiro.Client
	sm           *kiro.SessionManager
	prober       Prober
	closeProcess func() error
	clock        kiro.Clock
	log          *redact.Logger
	red          *redact.Redactor

	// 已填入默认值的期限，含义见 Config 的同名字段。
	responseDeadline time.Duration
	waitLimit        time.Duration
	pollInterval     time.Duration
	probeTimeout     time.Duration
	interruptTimeout time.Duration
	draftTTL         time.Duration
	turnRetention    time.Duration
	historyPageLimit int
	// probeColdStartWait 见 Config.ProbeColdStartWait（D12）。
	probeColdStartWait time.Duration

	// life 是 Adapter 的生命周期：Close（probe.go）调用 lifeCancel 取消它。waitForRun 的等待、订阅轮询与历史流的实时
	// 推送等后台工作都派生自它。
	life       context.Context
	lifeCancel context.CancelFunc

	// 各方法组的状态，类型定义在注释所列的文件中，由该文件的 newXxxState 初始化。不要定义与这些字段同名的方法。
	probe      *probeState     // probe.go（任务 17.2）
	sessions   *sessionsState  // sessions.go（任务 18.1）
	events     *eventsState    // events.go（任务 19.1）
	subs       *subscribeState // subscribe.go（任务 19.2）
	sends      *sendState      // send.go（任务 20.2）
	bodies     *bodyState      // body.go（任务 20.2）
	waits      *waitState      // wait.go（任务 21.1）
	approvals  *approvalState  // approval.go（任务 22.1）
	interrupts *interruptState // interrupt.go（任务 22.2）
	drafts     *draftState     // draft.go（任务 24.1）
	history    *historyState   // history.go（任务 25.1）
	detail     *detailState    // detail.go（任务 26.1）
	control    *controlState   // control.go（任务 26.2）
}

// 编译期确认 Adapter 实现设计列出的 SDK 接口，与 Probe 声明的能力标志保持一致（需求 7.10）。HistoryReader、
// StatusReader、PluginWideSubscriber、AgentUsageReader 与 ManagedTerminalLauncher 不实现（能力声明为 false），
// 因此不要给 Adapter 定义 ReadHistory、ReadStatus、SubscribePlugin、ReadAgentUsage 或 OpenManagedTerminal 方法。
var (
	_ pluginbridge.RemoteConversationAdapter = (*Adapter)(nil) // PluginAdapter + RunWaiter + SessionLister + SessionAttacher + SessionStarter
	_ pluginbridge.PluginAdapter             = (*Adapter)(nil) // probe、discover、send、subscribe、interrupt、verifyVisibility、close
	_ pluginbridge.RunWaiter                 = (*Adapter)(nil) // waitForRun
	_ pluginbridge.SessionLister             = (*Adapter)(nil) // listSessions
	_ pluginbridge.SessionAttacher           = (*Adapter)(nil) // attachSession
	_ pluginbridge.SessionStarter            = (*Adapter)(nil) // startSessionWithMessage
	_ pluginbridge.DraftOpener               = (*Adapter)(nil) // openDraft
	_ pluginbridge.DraftController           = (*Adapter)(nil) // controlDraft
	_ pluginbridge.DraftStarter              = (*Adapter)(nil) // startDraftWithMessage
	_ pluginbridge.HistoryStreamer           = (*Adapter)(nil) // readHistoryStream
	_ pluginbridge.DetailReader              = (*Adapter)(nil) // readDetail
	_ pluginbridge.SessionController         = (*Adapter)(nil) // controlSession
	_ pluginbridge.ApprovalResolver          = (*Adapter)(nil) // resolveApproval
)

// New 按 cfg 构造 Adapter，并设置 cfg.Sessions 的钩子（替换之前的设置）。Client、Sessions 或 Prober 为 nil 时 panic。
//
// 五个钩子接到的处理函数（同一钩子有多个处理函数时按下列顺序依次调用）：
//   - Update → handleLiveUpdate（events.go，进度事件与 session.updated）、historyLiveUpdate（history.go，实时历史流）
//   - TurnEnded → handleTurnEnded（events.go，终态事件推送给订阅）、historyTurnEnded（history.go，实时历史流的收尾）
//   - ApprovalRequested → handleApprovalRequested（approval.go，approval.required）
//   - ApprovalSettled → handleApprovalSettled（approval.go，approval.resolve）
//   - CatalogChanged → handleCatalogChanged（events.go，加载后目录变化的 session.updated）
func New(cfg Config) *Adapter {
	if cfg.Client == nil {
		panic("adapter.New：Client 不能为 nil")
	}
	if cfg.Sessions == nil {
		panic("adapter.New：Sessions 不能为 nil")
	}
	if cfg.Prober == nil {
		panic("adapter.New：Prober 不能为 nil")
	}
	a := &Adapter{
		client:           cfg.Client,
		sm:               cfg.Sessions,
		prober:           cfg.Prober,
		closeProcess:     cfg.CloseProcess,
		clock:            cfg.Clock,
		log:              cfg.Logger,
		red:              cfg.Redactor,
		responseDeadline: durationOr(cfg.ResponseDeadline, DefaultResponseDeadline),
		waitLimit:        durationOr(cfg.WaitLimit, DefaultWaitLimit),
		pollInterval:     durationOr(cfg.PollInterval, DefaultPollInterval),
		probeTimeout:     durationOr(cfg.ProbeTimeout, DefaultProbeTimeout),
		interruptTimeout: durationOr(cfg.InterruptTimeout, DefaultInterruptTimeout),
		draftTTL:         durationOr(cfg.DraftTTL, DefaultDraftTTL),
		turnRetention:    durationOr(cfg.TurnRetention, kiro.DefaultTurnRetention),
		historyPageLimit: cfg.HistoryPageLimit,
		// 冷启动时 probe 等待 Kiro CLI 就绪的上限（D12）。
		probeColdStartWait: durationOr(cfg.ProbeColdStartWait, DefaultProbeColdStartWait),
	}
	if a.clock == nil {
		a.clock = kiro.SystemClock()
	}
	if a.log == nil {
		a.log = redact.DefaultLogger()
	}
	if a.red == nil {
		a.red = redact.Default()
	}
	if a.historyPageLimit <= 0 {
		a.historyPageLimit = kiro.DefaultReplayLimit
	}
	a.life, a.lifeCancel = context.WithCancel(context.Background())

	a.probe = newProbeState()
	a.sessions = newSessionsState()
	a.events = newEventsState()
	a.subs = newSubscribeState()
	a.sends = newSendState()
	a.bodies = newBodyState()
	a.waits = newWaitState()
	a.approvals = newApprovalState()
	a.interrupts = newInterruptState()
	a.drafts = newDraftState()
	a.history = newHistoryState()
	a.detail = newDetailState()
	a.control = newControlState()

	a.sm.SetHooks(kiro.SessionHooks{
		Update: func(u kiro.LiveUpdate) {
			a.handleLiveUpdate(u)
			a.historyLiveUpdate(u)
		},
		TurnEnded: func(rec kiro.TurnRecord) {
			a.handleTurnEnded(rec)
			a.historyTurnEnded(rec)
		},
		ApprovalRequested: a.handleApprovalRequested,
		ApprovalSettled:   a.handleApprovalSettled,
		CatalogChanged:    a.handleCatalogChanged,
	})
	return a
}

// ID 返回 Plugin_ID kiro（PluginAdapter）。
func (a *Adapter) ID() string { return PluginID }

// ---- 各组共用的辅助（本文件实现）----

// now 返回注入时钟的当前时间。事件的 CreatedAt、草稿的创建时间等都取它。
func (a *Adapter) now() time.Time { return a.clock.Now() }

// sleep 在注入的时钟上等待 d；ctx 先结束时提前返回 ctx.Err()。订阅轮询等用它，测试推进 ManualClock 即可。
func (a *Adapter) sleep(ctx context.Context, d time.Duration) error {
	return kiro.Sleep(ctx, a.clock, d)
}

// withTimeout 返回在注入的时钟上经过 d 之后结束的 ctx，以及释放计时器的 cancel（用完必须调用）。测试注入
// kiro.ManualClock 时推进虚拟时间即可触发。到期后 ctx.Err() 为 context.DeadlineExceeded（与 context.WithTimeout 一致）；
// 从它派生的 context 的 Err() 为 context.Canceled，用 deadlineExceeded 判断是否因期限结束。父 context 先结束时取父的
// 错误。Deadline() 只反映父 context 的期限：计算剩余时间以 a.now() 为准。d 不大于 0 时 ctx 立即到期。
func (a *Adapter) withTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	inner, cancel := context.WithCancelCause(parent)
	timer := a.clock.AfterFunc(d, func() { cancel(context.DeadlineExceeded) })
	return clockTimeoutCtx{inner}, func() {
		timer.Stop()
		cancel(context.Canceled)
	}
}

// clockTimeoutCtx 让 withTimeout 的期限到达时 Err 返回 context.DeadlineExceeded。
type clockTimeoutCtx struct{ context.Context }

// Err 在期限到达时返回 context.DeadlineExceeded，其余情况同内层 context。
func (c clockTimeoutCtx) Err() error {
	err := c.Context.Err()
	if err != nil && errors.Is(context.Cause(c.Context), context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return err
}

// deadlineExceeded 报告 ctx 是否因期限到达而结束：withTimeout 的期限（包括从它派生的 context）或父 context 的期限。
func deadlineExceeded(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(context.Cause(ctx), context.DeadlineExceeded)
}

// advertises 报告当前 Kiro_ACP_Process 是否公布了 method（kiro.InitializeResult.Advertises：受能力约束的标准方法看
// Initialize_Result，Kiro 扩展看 Extension_Method_List，需求 5.6）；尚未完成 initialize 时为 false。不启动进程。
// 例如 a.advertises(kiro.MethodSessionSteer) 决定 send 与 resolveApproval 是否走 steer 分支（需求 10.7、16.6）。
func (a *Adapter) advertises(method string) bool {
	init, ok := a.client.Initialized()
	return ok && init.Advertises(method)
}

// sessionIDOf 返回 Hub 传入的 NativeSession 对应的 Kiro sessionId：NativeSessionID，为空时取 NativeThreadID
// （listSessions 返回的两者相同）。会话 ID 原样传递，不假设格式；两者都为空时返回空串，调用方返回参数错误。
func sessionIDOf(s pluginbridge.NativeSession) string {
	if strings.TrimSpace(s.NativeSessionID) != "" {
		return s.NativeSessionID
	}
	if strings.TrimSpace(s.NativeThreadID) != "" {
		return s.NativeThreadID
	}
	return ""
}

// truncateText 把 s 截断到 limit 个字符（rune）以内，截断时以省略号结尾；limit 不大于 0 时返回空串。
func truncateText(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	r := []rune(s)
	return string(r[:limit-1]) + "…"
}

// errField 返回记录 err 的日志字段。错误文本含 session/new、session/load 或 session/close（kiro.ACPError 的文本带方法名）
// 时只记录错误分类（error_kind），避免与 session_id 字段同行被真实冒烟误判为会话的打开或关闭；其余错误照常记录
// （Logger 会脱敏）。err 为 nil 时返回被忽略的零值字段。
func errField(err error) redact.Field {
	if err == nil {
		return redact.Field{}
	}
	text := err.Error()
	for _, method := range []string{kiro.MethodSessionNew, kiro.MethodSessionLoad, kiro.MethodSessionClose} {
		if strings.Contains(text, method) {
			return redact.String("error_kind", string(kiro.ClassifyError(err)))
		}
	}
	return redact.Err(err)
}

func durationOr(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}
