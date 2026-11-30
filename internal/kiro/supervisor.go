package kiro

// 本文件实现 ACP 进程监管 Supervisor（任务 14.1；需求 4.1–4.12、7.1–7.5；设计 ACP Process Lifecycle 与
// Diagnostics Mapping）。
//
// Supervisor 独占一个后台进程 kiro-cli acp --agent-engine=v3，所有会话共用（需求 4.1、4.2）：
//
//   - 启动前经 Locator 定位，后台经 VersionChecker 读取版本；启动后发送 initialize（protocolVersion 1，clientInfo 为
//     prism-plugin-kiro 与插件版本，clientCapabilities 为空对象：插件没有实现任何客户端能力），30 秒内没有
//     Initialize_Result 就结束进程（需求 4.3、4.5）。不调用认证方法，依赖 Kiro CLI 已保存的登录状态（需求 4.7）。
//   - Supervisor 自己只发 initialize 与 session/list。session/update 与 session/request_permission 的处理器由 ACPClient
//     在首次使用某个连接时注册，Conn 返回之前连接上没有任何会话请求，因此处理器总在首个 session/new 或 session/load
//     之前注册（需求 4.4）。
//   - 进程意外退出时连接关闭，挂起的请求（包括 session/prompt）以 ErrConnClosed 结束，OnExit 的回调收到通知；之后有
//     请求需要 Kiro CLI 时重新启动（Probe 也算，在后台启动），不重发任何请求（需求 4.8、4.9、4.11）。
//   - 连续启动失败时，下一次启动之前等待从 1 秒起倍增、不超过 30 秒的间隔（从最近一次失败算起）；连续 5 次失败后
//     停止自动重启，直到下一次 Probe（需求 4.9、4.10）。kiro-cli 未找到不算启动失败。
//   - 诊断由 DiagnosticInput 与 Diagnose（diagnostic.go）映射（需求 7）。Probe 立即返回诊断快照；进程已初始化而诊断
//     不是 ready（例如需要认证）时，Probe 在后台发起一次 session/list，成功后转为 ready（设计的恢复路径）。
//   - Close 关闭 stdin，在 5 秒内结束进程（需求 4.12）。对各 Active_Turn 发 session/cancel、对各 Loaded_Session 发
//     session/close 由适配器在调用 Close 之前完成。
//
// 期限（30 秒初始化、退避与 5 秒关闭）经可注入的 Clock 计时；只用于兜底的内部等待（例如进程退出后读完 stdout）用真实
// 时间。平台相关的孤儿防护经 proc_hook.go 的钩子接入（任务 14.2）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// ClientInfoName 是 initialize 的 clientInfo.name（需求 4.3）。其他 Kiro 客户端遇到会话占用冲突时，错误信息中显示的
// 就是这个名称，因此固定为可读的 prism-plugin-kiro。
const ClientInfoName = "prism-plugin-kiro"

// ACPProtocolVersion 是 initialize 声明的 ACP 协议版本（需求 4.3）。
const ACPProtocolVersion = 1

// Supervisor 的默认期限与次数，可经 SupervisorConfig 调整（测试用）。
const (
	DefaultInitTimeout      = 30 * time.Second // 启动后等待 Initialize_Result 的期限（需求 4.5）
	DefaultBackoffBase      = time.Second      // 连续启动失败的第一次重试间隔（需求 4.9）
	DefaultBackoffMax       = 30 * time.Second // 重试间隔的上限（需求 4.9）
	DefaultMaxStartFailures = 5                // 停止自动重启前允许的连续启动失败次数（需求 4.10）
	DefaultCloseTimeout     = 5 * time.Second  // Close 结束进程的期限（需求 4.12）
)

// supervisorArgs 是启动 kiro-cli 的固定参数（需求 4.1）：不含 --agent、--model、--effort、--trust-all-tools、
// --trust-tools 与 --auth-method=client。
var supervisorArgs = []string{"acp", "--agent-engine=v3"}

// 只用于兜底的内部等待，都是真实时间。
const (
	// supWaitDelay 是 kiro-cli 退出后等待 stderr 管道关闭的最长时间（exec.Cmd.WaitDelay）：子孙进程继承了 stderr 时
	// 也不让 Wait 一直不返回。
	supWaitDelay = 500 * time.Millisecond
	// supDrainTimeout 是 kiro-cli 退出后等待读完 stdout 的最长时间：通常 stdout 随进程一起关闭，被子孙进程继承时
	// 超过它就关闭连接。
	supDrainTimeout = time.Second
	// supStaleGrace 是新的启动等待上一个进程完成退出处理的时间；上一个进程的连接已经关闭却迟迟不退出时，超过它就
	// 强制结束该进程。
	supStaleGrace = 2 * time.Second
	// supKillWait 是强制结束进程之后等待它退出的最长时间。
	supKillWait = 2 * time.Second
	// supListTimeout 是 Supervisor 自己发起的 session/list 的期限。
	supListTimeout = 28 * time.Second
	// supTailLines 与 supTailLineBytes 是为说明启动失败而保留的 stderr 行数与每行的字节上限。
	supTailLines     = 8
	supTailLineBytes = 1024
)

// supClosedReason 是 Supervisor 关闭之后 UnavailableError 的说明。
const supClosedReason = "插件正在关闭，Kiro CLI 不再可用"

// supUnknownReason 是诊断没有给出原因时 UnavailableError 的说明（正常情况下不会出现）。
const supUnknownReason = "Kiro CLI 暂时不可用，请稍后重试"

// 日志消息。路径、退出码与原因放在字段中，由 Logger 脱敏。
const (
	supMsgStarted        redact.Message = "已启动 Kiro CLI"
	supMsgInitialized    redact.Message = "Kiro CLI 已完成初始化"
	supMsgProtocol       redact.Message = "Kiro CLI 返回的 ACP 协议版本与插件声明的不同，继续运行"
	supMsgCapsMissing    redact.Message = "Kiro CLI 缺少插件需要的能力"
	supMsgInitTimeout    redact.Message = "Kiro CLI 在期限内没有完成初始化，已结束进程"
	supMsgStartFailed    redact.Message = "Kiro CLI 启动失败"
	supMsgRestartStopped redact.Message = "Kiro CLI 连续启动失败，已停止自动重启，等待下一次重新检查"
	supMsgProbeResume    redact.Message = "收到重新检查，恢复启动 Kiro CLI"
	supMsgUnexpectedExit redact.Message = "Kiro CLI 进程意外退出"
	supMsgExited         redact.Message = "Kiro CLI 进程已退出"
	supMsgAuthRequired   redact.Message = "Kiro 需要登录：请在终端运行 kiro-cli login"
	supMsgReady          redact.Message = "Kiro CLI 已就绪"
	supMsgListFailed     redact.Message = "Kiro CLI 读取会话列表失败"
	supMsgAdoptFailed    redact.Message = "无法为 Kiro CLI 进程设置孤儿防护，继续运行"
	supMsgForceKill      redact.Message = "Kiro CLI 没有在期限内退出，已强制结束"
	supMsgSignalFailed   redact.Message = "结束 Kiro CLI 进程失败"
	supMsgStale          redact.Message = "上一个 Kiro CLI 进程的连接已关闭但进程没有退出，已强制结束"
	supMsgCloseFailed    redact.Message = "强制结束后 Kiro CLI 进程仍未退出"
	supMsgClosed         redact.Message = "已停止 Kiro CLI 进程监管"
	supMsgCallbackPanic  redact.Message = "进程退出回调异常，已恢复"
)

var (
	// ErrSupervisorClosed 表示 Supervisor 已关闭（adapter.close 或插件的 stdin 关闭之后），不再启动 Kiro CLI。
	ErrSupervisorClosed = errors.New("Kiro CLI 进程监管已关闭")
	// ErrRestartStopped 表示连续启动失败达到上限，已停止自动重启，直到下一次 Probe（需求 4.10）。
	ErrRestartStopped = errors.New("Kiro CLI 连续启动失败，已停止自动重启")

	errInitTimeout      = errors.New("Kiro CLI 没有在期限内返回初始化结果")
	errExitedBeforeInit = errors.New("Kiro CLI 在返回初始化结果之前退出")
	errStillRunning     = errors.New("强制结束后 Kiro CLI 进程仍未退出")
)

// UnavailableError 是 Conn 无法提供连接时返回的错误：Kiro CLI 未安装、启动失败、已停止自动重启、等待启动时 ctx
// 结束，或 Supervisor 已关闭。Reason 与当时诊断的 summary（即 Capability.UnavailableReason）一致，是已脱敏的中文
// 说明，可以直接返回给 Hub；Err 是具体原因（*LocateError、ErrRestartStopped、ErrSupervisorClosed、ctx 的错误等），
// 可能含路径，外发前须脱敏。
type UnavailableError struct {
	Reason string
	Err    error
}

// Error 返回 Reason。
func (e *UnavailableError) Error() string { return e.Reason }

// Unwrap 返回具体原因。
func (e *UnavailableError) Unwrap() error { return e.Err }

// SupervisorConfig 是 NewSupervisor 的参数，零值字段使用默认值。
type SupervisorConfig struct {
	// Locator 定位 kiro-cli；nil 时用读取真实环境的 NewLocator(LocatorConfig{})。
	Locator *Locator
	// Version 读取 kiro-cli --version 的版本号（诊断的 actual_version）；nil 时用默认的 VersionChecker。
	Version *VersionChecker
	// ClientVersion 是插件版本，写进 initialize 的 clientInfo.version；为空时为 "0.0.0"。
	ClientVersion string
	// Clock 计时初始化期限、启动退避与关闭期限；nil 时用 SystemClock()。
	Clock Clock
	// Logger 写中文运行日志（kiro-cli 的 stderr 也经它转写）；nil 时用 redact.DefaultLogger()。
	Logger *redact.Logger
	// Redactor 脱敏诊断文本；nil 时用 redact.Default()。
	Redactor *redact.Redactor

	// InitTimeout 是启动后等待 Initialize_Result 的期限，默认 30 秒（需求 4.5）。
	InitTimeout time.Duration
	// BackoffBase 与 BackoffMax 是连续启动失败时的第一次重试间隔与上限，默认 1 秒与 30 秒（需求 4.9）。
	BackoffBase time.Duration
	BackoffMax  time.Duration
	// MaxStartFailures 是停止自动重启前允许的连续启动失败次数，默认 5（需求 4.10）。
	MaxStartFailures int
	// CloseTimeout 是 Close 结束进程的期限，默认 5 秒（需求 4.12）。
	CloseTimeout time.Duration

	// Dir 是 kiro-cli 的工作目录；为空时继承插件的工作目录。会话的工作目录由 session/new 与 session/load 的 cwd
	// 决定，与它无关。
	Dir string
	// Env 是追加给 kiro-cli 的环境变量（KEY=VALUE，同名时覆盖插件自身的值）；为空时 kiro-cli 继承插件的环境。
	Env []string
	// MaxLineBytes 是读取 kiro-cli stdout 的单行上限；不大于 0 时用 DefaultMaxLineBytes。
	MaxLineBytes int
}

// ProcessExit 描述一次 Kiro_ACP_Process 的退出，是 OnExit 回调的参数。
type ProcessExit struct {
	// Generation 是进程的序号：Supervisor 启动的第几个进程，从 1 开始。
	Generation uint64
	// Conn 是该进程上的连接，已经关闭：挂起的请求（包括 session/prompt）都已以 ErrConnClosed 结束。
	Conn *Conn
	// Initialized 报告进程是否返回过 Initialize_Result。为 false 时进程没有打开过会话（启动失败或启动中被关闭）。
	Initialized bool
	// Unexpected 为 true 表示进程自行退出；为 false 表示由插件结束（Close、初始化超时或 initialize 出错）。
	Unexpected bool
	// ExitCode 是退出码；被信号结束或无法取得时为 -1。
	ExitCode int
	// At 是 Supervisor 观察到退出的时间（Clock.Now）。
	At time.Time
}

// Supervisor 独占并监管 Kiro_ACP_Process，实现 ConnProvider 与 CallObserver，供 ACPClient 使用；Probe、Report 与
// StartInProgress 供 adapter.probe 使用。并发安全。用法：
//
//	sup := kiro.NewSupervisor(kiro.SupervisorConfig{Locator: loc, ClientVersion: "0.1.0", Logger: log})
//	client := kiro.NewACPClient(sup, kiro.ClientOptions{Logger: log})
//	stop := sup.OnExit(func(e kiro.ProcessExit) { /* 清理该进程上的会话状态 */ })
type Supervisor struct {
	locator       *Locator
	version       *VersionChecker
	clock         Clock
	log           *redact.Logger
	red           *redact.Redactor
	clientVersion string
	initTimeout   time.Duration
	backoffBase   time.Duration
	backoffMax    time.Duration
	maxFailures   int
	closeTimeout  time.Duration
	dir           string
	env           []string
	maxLine       int

	// bgCtx 在 Close 时取消，约束后台的 session/list 与版本读取。
	bgCtx    context.Context
	bgCancel context.CancelFunc
	// closing 在 Close 开始时关闭，打断进行中的启动。
	closing   chan struct{}
	closeOnce sync.Once
	closeErr  error

	mu       sync.Mutex
	closed   bool
	din      DiagnosticInput // 诊断输入；Phase 与 Version 在 inputLocked 中填写
	failedAt time.Time       // 最近一次启动失败的时间（Clock.Now），退避从这里算起
	proc     *supProc        // 当前进程：启动中或已初始化，退出后为 nil
	last     *supProc        // 最近启动的进程；下一个进程等它的退出处理结束后才启动（至多一个实例）
	attempt  *supAttempt     // 进行中的启动（含退避等待），同一时刻至多一个
	gen      uint64
	listing  bool // Supervisor 自己的 session/list 正在进行（同一时刻至多一个）
	verBusy  bool
	verPath  string // din.Version 对应的可执行文件
	subs     []supSubscriber
	subSeq   uint64
}

// 编译期确认 Supervisor 实现了 ACPClient 需要的接口。
var (
	_ ConnProvider = (*Supervisor)(nil)
	_ CallObserver = (*Supervisor)(nil)
)

// supProc 是 Supervisor 启动的一个 kiro-cli 进程。
type supProc struct {
	gen       uint64
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    *os.File // 读端，连接从这里读取
	conn      *Conn
	handle    procHandle
	stderr    *StderrWriter
	tail      *supStderrTail
	startedAt time.Time

	exited   chan struct{} // 进程已退出（cmd.Wait 已返回，stderr 已读完）
	finished chan struct{} // 退出处理已完成：连接已关闭，OnExit 回调已返回
	exitCode int           // 在 exited 关闭之前写入

	// 以下字段由 Supervisor.mu 保护。
	initialized bool
	init        InitializeResult
	stopping    bool // 由插件结束：Close、初始化超时或 initialize 出错
}

// exitCodeOr 返回退出码；进程尚未退出时返回 -1。
func (p *supProc) exitCodeOr() int {
	select {
	case <-p.exited:
		return p.exitCode
	default:
		return -1
	}
}

// supAttempt 是一次进行中的启动，结果在 done 关闭之前写入。
type supAttempt struct {
	done chan struct{}
	conn *Conn
	init InitializeResult
	err  error
}

type supSubscriber struct {
	id uint64
	fn func(ProcessExit)
}

// initializeRequest 是 initialize 的参数（docs/CONTRACT.md 的 initialize 小节）。clientCapabilities 为空对象：
// 插件没有实现文件系统、终端等任何客户端能力（需求 4.3）。
type initializeRequest struct {
	ProtocolVersion    int                  `json:"protocolVersion"`
	ClientCapabilities struct{}             `json:"clientCapabilities"`
	ClientInfo         initializeClientInfo `json:"clientInfo"`
}

type initializeClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// NewSupervisor 返回按 cfg 监管 kiro-cli 的 Supervisor。它不立即启动进程：第一次 Conn 或 Probe 时才启动。
func NewSupervisor(cfg SupervisorConfig) *Supervisor {
	red := cfg.Redactor
	if red == nil {
		red = redact.Default()
	}
	log := cfg.Logger
	if log == nil {
		log = redact.DefaultLogger()
	}
	s := &Supervisor{
		locator:       cfg.Locator,
		version:       cfg.Version,
		clock:         clockOr(cfg.Clock),
		log:           log,
		red:           red,
		clientVersion: strings.TrimSpace(cfg.ClientVersion),
		initTimeout:   supDurationOr(cfg.InitTimeout, DefaultInitTimeout),
		backoffBase:   supDurationOr(cfg.BackoffBase, DefaultBackoffBase),
		backoffMax:    supDurationOr(cfg.BackoffMax, DefaultBackoffMax),
		maxFailures:   cfg.MaxStartFailures,
		closeTimeout:  supDurationOr(cfg.CloseTimeout, DefaultCloseTimeout),
		dir:           cfg.Dir,
		env:           slices.Clone(cfg.Env),
		maxLine:       cfg.MaxLineBytes,
		closing:       make(chan struct{}),
	}
	if s.locator == nil {
		s.locator = NewLocator(LocatorConfig{Redactor: red, Logger: log})
	}
	if s.version == nil {
		s.version = NewVersionChecker(VersionCheckerConfig{Redactor: red, Logger: log})
	}
	if s.clientVersion == "" {
		s.clientVersion = "0.0.0"
	}
	if s.maxFailures <= 0 {
		s.maxFailures = DefaultMaxStartFailures
	}
	if s.backoffMax < s.backoffBase {
		s.backoffMax = s.backoffBase
	}
	s.bgCtx, s.bgCancel = context.WithCancel(context.Background())
	return s
}

func supDurationOr(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// supBackoff 返回连续 failures 次启动失败之后、下一次启动之前的等待：从 base 起倍增，不超过 limit（需求 4.9）；
// failures 不大于 0 时为 0。
func supBackoff(failures int, base, limit time.Duration) time.Duration {
	if failures <= 0 {
		return 0
	}
	d := base
	for i := 1; i < failures && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

// ---- ConnProvider 与 CallObserver ----

// Conn 返回当前进程上已初始化的连接及其 Initialize_Result（实现 ConnProvider）。进程未运行时启动它，或加入进行中
// 的启动，直到 initialize 完成、启动失败或 ctx 结束；连续启动失败后先等待退避间隔（需求 4.9）。失败时返回
// *UnavailableError，Reason 与当时的诊断一致。已停止自动重启时立即返回 ErrRestartStopped，不启动进程，直到下一次
// Probe（需求 4.10）。ctx 结束时启动在后台继续。
func (s *Supervisor) Conn(ctx context.Context) (*Conn, InitializeResult, error) {
	s.mu.Lock()
	if p := s.liveLocked(); p != nil {
		conn, init := p.conn, p.init
		s.mu.Unlock()
		return conn, init, nil
	}
	var cause error
	switch {
	case s.closed:
		cause = ErrSupervisorClosed
	case s.din.RestartStopped:
		cause = ErrRestartStopped
	}
	if cause != nil {
		err := s.unavailableLocked(cause)
		s.mu.Unlock()
		return nil, InitializeResult{}, err
	}
	a := s.attempt
	if a == nil {
		a = s.beginAttemptLocked()
	}
	s.mu.Unlock()
	select {
	case <-a.done:
		return a.conn, a.init, a.err
	case <-ctx.Done():
		s.mu.Lock()
		err := s.unavailableLocked(ctx.Err())
		s.mu.Unlock()
		return nil, InitializeResult{}, err
	}
}

// Current 返回当前已初始化的连接，不启动进程（实现 ConnProvider）；没有时 ok 为 false。
func (s *Supervisor) Current() (*Conn, InitializeResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.liveLocked(); p != nil {
		return p.conn, p.init, true
	}
	return nil, InitializeResult{}, false
}

// Diagnostic 返回诊断快照（实现 ConnProvider），等于 Report().Diagnostic。不触发任何动作。
func (s *Supervisor) Diagnostic() pluginbridge.Diagnostic { return s.Report().Diagnostic }

// ObserveCall 实现 CallObserver：ACPClient 在每次请求结束后以方法名与已分类的错误调用它。需要认证的错误让诊断转为
// needs_configuration，进程重启后仍保留（需求 4.6）；当前进程上 session/list 的结果决定诊断是否为 ready（需求 7.3）；
// 额度用尽不改变诊断（需求 7.13）。ctx 结束与连接关闭说明不了 Kiro 的状态，不计入。
func (s *Supervisor) ObserveCall(method string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noteCallLocked(method, err)
}

// ---- 诊断与 probe ----

// Report 返回诊断快照（Available、UnavailableReason 与 Diagnostic，见 Diagnose），不触发任何动作。
func (s *Supervisor) Report() DiagnosticReport {
	s.mu.Lock()
	in := s.inputLocked()
	s.mu.Unlock()
	return Diagnose(in, s.red)
}

// Probe 供 adapter.probe 调用：立即返回诊断快照（需求 7.1），不等待进程启动或 session/list。返回之前：
//
//   - 已停止自动重启时恢复启动（需求 4.10）。
//   - 进程未运行且没有进行中的启动时重新定位 kiro-cli（需求 3.5），找到后在后台启动，遵守退避间隔（需求 4.9）：probe
//     也算需要 Kiro CLI 的请求，避免 Hub 因 Available 为 false 不再发请求、插件也就不再重启的僵局。
//   - 进程已初始化而诊断不是 ready（例如需要认证）时，在后台发起一次 session/list（同一时刻至多一个，不等待结果），
//     成功后诊断转为 ready：用户登录后点“重新检查”即可恢复（设计 Diagnostics Mapping 的恢复路径）。
func (s *Supervisor) Probe() DiagnosticReport {
	s.mu.Lock()
	if !s.closed {
		if s.din.RestartStopped {
			s.din.RestartStopped = false
			s.log.Info(supMsgProbeResume, redact.Int("failures", s.din.StartFailures))
		}
		if p := s.liveLocked(); p != nil {
			if !s.readyLocked() {
				s.startListLocked(p)
			}
		} else if s.attempt == nil {
			s.mu.Unlock()
			_, lerr := s.locator.Locate()
			s.mu.Lock()
			s.din.LocateErr = lerr
			if lerr == nil && !s.closed && !s.din.RestartStopped && s.attempt == nil && s.liveLocked() == nil {
				s.beginAttemptLocked()
			}
		}
	}
	in := s.inputLocked()
	s.mu.Unlock()
	return Diagnose(in, s.red)
}

// StartInProgress 报告是否有首次启动或进程退出后的重启正在进行：已经开始的启动（等待上一个进程完成退出处理、定位
// kiro-cli、启动进程或等待 Initialize_Result）还没有结束，且此前没有连续启动失败。启动失败之后的重试要先等待退避间隔
// （需求 4.9），不算在内；没有进行中的启动（包括已初始化、已停止自动重启、未找到 kiro-cli）与 Supervisor 关闭之后都为
// false。只读，不触发任何动作。
//
// adapter.probe 用它区分诊断相同的两种情形（D12）：冷启动时 Probe 刚开始启动、kiro-cli 进程还没有启动，与启动失败后的
// 退避等待，两者的诊断都是 connecting 且 facts.running 为 false；前者 probe 等待进程就绪，后者立即返回。
func (s *Supervisor) StartInProgress() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && s.attempt != nil && s.din.StartFailures == 0
}

// OnExit 注册进程退出的回调，返回取消注册的函数。每个 Kiro_ACP_Process 退出后（包括启动失败与 Close 结束的进程），
// 已注册的回调按注册顺序在 Supervisor 的后台 goroutine 中同步调用一次：此时该进程的连接已经关闭，挂起的请求
// （包括 session/prompt）都已以 ErrConnClosed 结束；下一个进程在全部回调返回之后才会启动，因此回调中清理的状态
// （例如该进程上的 Loaded_Session 与 Active_Turn）不会与新进程混淆。回调必须很快返回，且不得在其中调用 Conn、
// ACPClient 的请求方法或 Close（它们会等待下一个进程，而下一个进程在等回调返回）；可以调用 Current、Report 与
// Diagnostic。
func (s *Supervisor) OnExit(fn func(ProcessExit)) (cancel func()) {
	if fn == nil {
		return func() {}
	}
	s.mu.Lock()
	s.subSeq++
	id := s.subSeq
	s.subs = append(s.subs, supSubscriber{id: id, fn: fn})
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.subs = slices.DeleteFunc(s.subs, func(sub supSubscriber) bool { return sub.id == id })
	}
}

// Close 结束 Kiro_ACP_Process 并停止监管（adapter.close 或插件的 stdin 关闭时调用，需求 4.12）：关闭 kiro-cli 的
// stdin（kiro-cli 读到 EOF 后退出），在关闭期限（默认 5 秒）的 2/5 处仍未退出时调用平台钩子的 Interrupt，4/5 处
// 强制结束，保证在期限内结束进程。进行中的启动被放弃；之后 Conn 返回 ErrSupervisorClosed，Probe 不再启动进程。
// 对各 Active_Turn 发 session/cancel、对各 Loaded_Session 发 session/close 由调用方在 Close 之前完成，这些请求在
// Close 之前照常发出。可以重复调用，之后的调用返回第一次的结果。
func (s *Supervisor) Close() error {
	s.closeOnce.Do(func() {
		start := s.clock.Now()
		s.mu.Lock()
		s.closed = true
		close(s.closing)
		p, a := s.proc, s.attempt
		if p != nil {
			p.stopping = true
		}
		s.mu.Unlock()
		s.bgCancel()
		var err error
		if p != nil {
			err = s.stop(p)
		}
		if a != nil {
			<-a.done
		}
		if p != nil {
			s.waitFinished(p)
		}
		s.closeErr = err
		s.log.Info(supMsgClosed, redact.Duration("elapsed", s.clock.Now().Sub(start)))
	})
	return s.closeErr
}

// ---- 内部状态 ----

// liveLocked 返回已初始化、连接仍打开、且没有被插件结束的当前进程，没有时返回 nil。
func (s *Supervisor) liveLocked() *supProc {
	p := s.proc
	if p == nil || !p.initialized || p.stopping || p.conn.Err() != nil {
		return nil
	}
	return p
}

// inputLocked 返回当前的诊断输入，填好 Phase。
func (s *Supervisor) inputLocked() DiagnosticInput {
	in := s.din
	switch p := s.proc; {
	case s.liveLocked() != nil:
		in.Phase = ProcessInitialized
	case p != nil && !p.initialized && !p.stopping:
		in.Phase = ProcessStarting
	default:
		in.Phase = ProcessIdle
	}
	return in
}

// readyLocked 报告诊断是否为 ready。
func (s *Supervisor) readyLocked() bool { return Diagnose(s.inputLocked(), s.red).Available }

// unavailableLocked 返回以当前诊断说明 cause 的 *UnavailableError。
func (s *Supervisor) unavailableLocked(cause error) *UnavailableError {
	reason := Diagnose(s.inputLocked(), s.red).UnavailableReason
	switch {
	case s.closed:
		reason = supClosedReason
	case reason == "":
		reason = supUnknownReason
	}
	return &UnavailableError{Reason: reason, Err: cause}
}

// noteCallLocked 按一次请求的结果更新诊断输入（见 ObserveCall）。
func (s *Supervisor) noteCallLocked(method string, err error) {
	if err == nil && method != MethodSessionList {
		return
	}
	if err != nil && supIgnoredError(err) {
		return
	}
	kind := supRequestErrorKind(err)
	wasAuth, wasReady := s.din.AuthRequired, s.readyLocked()
	if method == MethodSessionList && s.liveLocked() != nil {
		s.din.NoteSessionList(err, kind)
		if err != nil && kind == RequestErrorOther {
			s.log.Warn(supMsgListFailed, redact.Err(err))
		}
	} else if err != nil {
		// 进程不在运行时 session/list 的结果已经过时，只看它是否需要认证。
		s.din.NoteRequestError(kind)
	}
	if s.din.AuthRequired && !wasAuth {
		s.log.Warn(supMsgAuthRequired, redact.String("method", method))
	}
	if !wasReady && s.readyLocked() {
		s.log.Info(supMsgReady, redact.String("version", s.din.Version))
	}
}

// supIgnoredError 报告 err 是否说明不了 Kiro 的状态：ctx 结束、连接关闭、方法未公布（没有发出请求）或 Kiro CLI
// 本身不可用。
func supIgnoredError(err error) bool {
	var ue *UnavailableError
	return errors.Is(err, ErrConnClosed) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrNotAdvertised) || errors.As(err, &ue)
}

// supRequestErrorKind 把 ClassifyError 的结果映射为诊断关心的类别。
func supRequestErrorKind(err error) RequestErrorKind {
	switch ClassifyError(err) {
	case ErrorKindAuthRequired:
		return RequestErrorAuth
	case ErrorKindUsageLimitReached:
		return RequestErrorUsageLimit
	}
	return RequestErrorOther
}

// startListLocked 在 p 上后台发起一次 session/list（同一时刻至多一个），结果按 ObserveCall 的规则更新诊断。
// 已在进行、Supervisor 已关闭、session/list 未公布或缺少必需能力（列表成功也无法转为 ready）时不发起。
func (s *Supervisor) startListLocked(p *supProc) {
	if s.listing || s.closed || len(s.din.Capabilities.missing()) > 0 || !p.init.Advertises(MethodSessionList) {
		return
	}
	s.listing = true
	go s.runList(p)
}

func (s *Supervisor) runList(p *supProc) {
	ctx, cancel := context.WithTimeout(s.bgCtx, supListTimeout)
	err := MapACPError(p.conn.Call(ctx, MethodSessionList, listSessionsRequest{}, nil))
	cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listing = false
	if s.proc == p {
		s.noteCallLocked(MethodSessionList, err)
	}
}

// refreshVersion 在后台读取 path 处 kiro-cli 的版本（VersionChecker 有缓存，同一文件只执行一次 --version）。
func (s *Supervisor) refreshVersion(path string) {
	s.mu.Lock()
	if s.verBusy || s.closed {
		s.mu.Unlock()
		return
	}
	s.verBusy = true
	s.mu.Unlock()
	go func() {
		v, err := s.version.Version(s.bgCtx, path)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.verBusy = false
		switch {
		case err == nil:
			s.din.Version, s.verPath = v, path
		case s.verPath != path:
			// 换了可执行文件而读不到版本：不再报告旧文件的版本。
			s.din.Version, s.verPath = "", ""
		}
	}()
}

// ---- 启动 ----

// beginAttemptLocked 开始一次后台启动。
func (s *Supervisor) beginAttemptLocked() *supAttempt {
	a := &supAttempt{done: make(chan struct{})}
	s.attempt = a
	go s.runAttempt(a)
	return a
}

func (s *Supervisor) runAttempt(a *supAttempt) {
	conn, init, err := s.start()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempt == a {
		s.attempt = nil
	}
	a.conn, a.init, a.err = conn, init, err
	close(a.done)
	// 连接交给等待者之后，再发起确认连接可用的 session/list（需求 7.3）。
	if err == nil {
		if p := s.liveLocked(); p != nil && p.conn == conn {
			s.startListLocked(p)
		}
	}
}

func (s *Supervisor) closedResult() (*Conn, InitializeResult, error) {
	return nil, InitializeResult{}, &UnavailableError{Reason: supClosedReason, Err: ErrSupervisorClosed}
}

// start 执行一次启动：等上一个进程退出、等待退避、定位、启动进程并完成 initialize。
func (s *Supervisor) start() (*Conn, InitializeResult, error) {
	if !s.awaitPrevious() {
		return s.closedResult()
	}
	s.mu.Lock()
	var wait time.Duration
	if s.din.StartFailures > 0 {
		wait = s.failedAt.Add(supBackoff(s.din.StartFailures, s.backoffBase, s.backoffMax)).Sub(s.clock.Now())
	}
	s.mu.Unlock()
	if wait > 0 {
		t := s.clock.NewTimer(wait)
		select {
		case <-t.C():
		case <-s.closing:
			t.Stop()
			return s.closedResult()
		}
	}

	// 每次启动前重新定位：kiro-cli 可能已被删除、移动或升级。未找到不算启动失败。
	loc, lerr := s.locator.Locate()
	s.mu.Lock()
	s.din.LocateErr = lerr
	switch {
	case s.closed:
		s.mu.Unlock()
		return s.closedResult()
	case lerr != nil:
		err := s.unavailableLocked(lerr)
		s.mu.Unlock()
		return nil, InitializeResult{}, err
	}
	s.mu.Unlock()
	s.refreshVersion(loc.Path)

	p, err := s.spawn(loc.Path)
	if err != nil {
		return s.fail(nil, StartFailureExited, "无法启动 kiro-cli："+err.Error(), err)
	}
	s.mu.Lock()
	if s.closed {
		p.stopping = true
		s.mu.Unlock()
		s.kill(p)
		s.waitFinished(p)
		return s.closedResult()
	}
	s.proc, s.last = p, p
	s.din.Capabilities = RequiredCapabilities{}
	s.din.SessionListOK, s.din.SessionListError = false, ""
	s.mu.Unlock()
	return s.initialize(p)
}

// awaitPrevious 等上一个进程完成退出处理（需求 4.2：至多一个实例；OnExit 回调先于新进程）。上一个进程的连接已经
// 关闭却迟迟不退出时强制结束它。Supervisor 关闭时返回 false。
func (s *Supervisor) awaitPrevious() bool {
	s.mu.Lock()
	prev := s.last
	s.mu.Unlock()
	if prev == nil {
		return true
	}
	grace := time.NewTimer(supStaleGrace)
	defer grace.Stop()
	select {
	case <-prev.finished:
		return true
	case <-s.closing:
		return false
	case <-grace.C:
	}
	select {
	case <-prev.exited:
	default:
		s.mu.Lock()
		prev.stopping = true
		s.mu.Unlock()
		s.log.Warn(supMsgStale, redact.Int("generation", int(prev.gen)))
		s.kill(prev)
	}
	select {
	case <-prev.finished:
		return true
	case <-s.closing:
		return false
	}
}

// spawn 以固定参数启动 kiro-cli，并在其 stdio 之上建立连接。stdout 用 os.Pipe 直接交给子进程，连接读取它的读端：
// 进程是否退出由 cmd.Wait 判断，不依赖 stdout 何时结束；stderr 经 StderrWriter 转写为脱敏的中文日志，并保留最后
// 几行说明启动失败。
func (s *Supervisor) spawn(path string) (*supProc, error) {
	cmd := exec.Command(path, supervisorArgs...)
	cmd.Dir = s.dir
	if len(s.env) > 0 {
		cmd.Env = append(os.Environ(), s.env...)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	cmd.Stdout = pw
	sw := NewStderrWriter(s.log)
	tail := &supStderrTail{}
	cmd.Stderr = io.MultiWriter(sw, tail)
	cmd.WaitDelay = supWaitDelay
	procConfigure(cmd)
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		_ = stdin.Close()
		return nil, err
	}
	_ = pw.Close() // 父进程不保留写端：kiro-cli 退出后读端才能读到 EOF
	h, herr := procAdopt(cmd)
	if herr != nil {
		s.log.Warn(supMsgAdoptFailed, redact.Err(herr))
	}
	if h == nil {
		h = newProcBasicHandle(cmd)
	}
	s.mu.Lock()
	s.gen++
	gen := s.gen
	s.mu.Unlock()
	p := &supProc{
		gen:       gen,
		cmd:       cmd,
		stdin:     stdin,
		stdout:    pr,
		handle:    h,
		stderr:    sw,
		tail:      tail,
		startedAt: s.clock.Now(),
		exited:    make(chan struct{}),
		finished:  make(chan struct{}),
	}
	p.conn = NewConn(pr, stdin, ConnOptions{Logger: s.log, MaxLineBytes: s.maxLine})
	s.log.Info(supMsgStarted, redact.Int("generation", int(gen)), redact.Int("pid", cmd.Process.Pid),
		redact.String("path", path))
	go s.monitor(p)
	return p, nil
}

// initialize 发送 initialize 并等待 Initialize_Result，至多 initTimeout（需求 4.3、4.5）。
func (s *Supervisor) initialize(p *supProc) (*Conn, InitializeResult, error) {
	timer := s.clock.NewTimer(s.initTimeout)
	defer timer.Stop()
	params := initializeRequest{
		ProtocolVersion: ACPProtocolVersion,
		ClientInfo:      initializeClientInfo{Name: ClientInfoName, Version: s.clientVersion},
	}
	pc, err := p.conn.Go(context.Background(), MethodInitialize, params)
	if err != nil {
		// 连接已经关闭：进程在写出 initialize 之前就退出了。
		return s.failExited(p, timer)
	}
	select {
	case <-pc.Done():
	case <-timer.C():
		s.log.Warn(supMsgInitTimeout, redact.Int("generation", int(p.gen)), redact.Duration("timeout", s.initTimeout))
		return s.failStop(p, StartFailureInitTimeout, "", errInitTimeout)
	case <-s.closing:
		return s.closedResult()
	}
	raw, err := pc.Wait(context.Background())
	switch {
	case err == nil:
		return s.succeed(p, raw)
	case errors.Is(err, ErrConnClosed):
		return s.failExited(p, timer)
	default:
		err = MapACPError(err)
		return s.failStop(p, StartFailureExited, "initialize 返回错误："+err.Error(), err)
	}
}

// succeed 记录 Initialize_Result：连续失败计数清零，必需能力记入诊断（缺少时报告 incompatible，需求 7.4）。
func (s *Supervisor) succeed(p *supProc, raw json.RawMessage) (*Conn, InitializeResult, error) {
	var init InitializeResult
	if err := decodeLenient(raw, &init); err != nil {
		return s.failStop(p, StartFailureExited, "无法解析 initialize 的响应："+err.Error(), err)
	}
	caps := RequiredCapabilities{
		LoadSession:  init.AgentCapabilities.LoadSession,
		SessionList:  bool(init.AgentCapabilities.SessionCapabilities.List),
		SessionClose: bool(init.AgentCapabilities.SessionCapabilities.Close),
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return s.closedResult()
	}
	p.initialized, p.init = true, init
	s.din.StartFailures, s.din.LastStartFailure, s.din.StartFailureDetail = 0, StartFailureNone, ""
	s.din.RestartStopped = false
	s.din.Capabilities = caps
	elapsed := s.clock.Now().Sub(p.startedAt)
	s.mu.Unlock()
	s.log.Info(supMsgInitialized, redact.Int("generation", int(p.gen)), redact.Int("protocol_version", init.ProtocolVersion),
		redact.Duration("elapsed", elapsed))
	if init.ProtocolVersion != ACPProtocolVersion {
		s.log.Warn(supMsgProtocol, redact.Int("protocol_version", init.ProtocolVersion))
	}
	if missing := caps.missing(); len(missing) > 0 {
		s.log.Warn(supMsgCapsMissing, redact.String("missing", strings.Join(missing, "、")))
	}
	return p.conn, init, nil
}

// failExited 处理在返回 Initialize_Result 之前关闭了 stdout 的进程：等它退出（至多到初始化期限，之后强制结束），
// 按 stderr 判断是否拒绝了 --agent-engine=v3（需求 7.5），记一次启动失败。
func (s *Supervisor) failExited(p *supProc, timer Timer) (*Conn, InitializeResult, error) {
	select {
	case <-p.exited:
	case <-timer.C():
		select {
		case <-p.exited: // 恰好在期限到达时退出：仍按退出处理
		default:
			s.markStopping(p)
			s.kill(p)
			s.waitExited(p)
			return s.fail(p, StartFailureInitTimeout, "stdout 已关闭但进程没有退出", errInitTimeout)
		}
	case <-s.closing:
		return s.closedResult()
	}
	kind := StartFailureExited
	if p.tail.engineRejected() {
		kind = StartFailureEngineRejected
	}
	detail := fmt.Sprintf("kiro-cli 以退出码 %d 退出", p.exitCode)
	if line := p.tail.reason(); line != "" {
		detail += "：" + line
	}
	return s.fail(p, kind, detail, errExitedBeforeInit)
}

// failStop 结束仍在运行的进程（初始化超时或 initialize 出错），记一次启动失败。
func (s *Supervisor) failStop(p *supProc, kind StartFailure, detail string, cause error) (*Conn, InitializeResult, error) {
	s.markStopping(p)
	s.kill(p)
	s.waitExited(p)
	return s.fail(p, kind, detail, cause)
}

// fail 记一次启动失败（需求 4.9、4.10）：连续失败计数加一，从现在起计算下一次启动的退避；达到上限时停止自动重启。
// p 为 nil 表示进程没能启动。Supervisor 已关闭时不计数。
func (s *Supervisor) fail(p *supProc, kind StartFailure, detail string, cause error) (*Conn, InitializeResult, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return s.closedResult()
	}
	if p != nil && s.proc == p {
		s.proc = nil
	}
	s.din.StartFailures++
	s.din.LastStartFailure = kind
	s.din.StartFailureDetail = detail
	s.failedAt = s.clock.Now()
	failures := s.din.StartFailures
	stopped := failures >= s.maxFailures
	s.din.RestartStopped = stopped
	err := s.unavailableLocked(cause)
	s.mu.Unlock()
	fields := []redact.Field{redact.String("reason", string(kind)), redact.Int("failures", failures)}
	if detail != "" {
		fields = append(fields, redact.String("detail", detail))
	}
	if p != nil {
		fields = append(fields, redact.Int("generation", int(p.gen)), redact.Int("exit_code", p.exitCodeOr()))
	}
	s.log.Warn(supMsgStartFailed, fields...)
	if stopped {
		s.log.Warn(supMsgRestartStopped, redact.Int("failures", failures))
	}
	return nil, InitializeResult{}, err
}

func (s *Supervisor) markStopping(p *supProc) {
	s.mu.Lock()
	p.stopping = true
	s.mu.Unlock()
}

// kill 经平台钩子强制结束进程。
func (s *Supervisor) kill(p *supProc) {
	if err := p.handle.Kill(); err != nil {
		s.log.Warn(supMsgSignalFailed, redact.Int("generation", int(p.gen)), redact.Err(err))
	}
}

// waitExited 等进程退出，至多 supKillWait。
func (s *Supervisor) waitExited(p *supProc) {
	t := time.NewTimer(supKillWait)
	defer t.Stop()
	select {
	case <-p.exited:
	case <-t.C:
	}
}

// waitFinished 等进程完成退出处理，至多 supDrainTimeout+supKillWait。
func (s *Supervisor) waitFinished(p *supProc) {
	t := time.NewTimer(supDrainTimeout + supKillWait)
	defer t.Stop()
	select {
	case <-p.finished:
	case <-t.C:
	}
}

// ---- 退出与关闭 ----

// monitor 等待进程退出，然后读完 stdout、关闭连接、释放平台资源并通知订阅者。
func (s *Supervisor) monitor(p *supProc) {
	_ = p.cmd.Wait()
	_ = p.stderr.Close()
	p.tail.flush()
	p.exitCode = -1
	if p.cmd.ProcessState != nil {
		p.exitCode = p.cmd.ProcessState.ExitCode()
	}
	close(p.exited)

	// 进程退出前写出的最后几行（例如 initialize 的响应）可能还在管道中，先让连接读完再关闭。
	drain := time.NewTimer(supDrainTimeout)
	select {
	case <-p.conn.ReadDone():
		drain.Stop()
		_ = p.conn.Close()
		_ = p.stdout.Close()
	case <-drain.C:
		// 子孙进程仍持有 stdout：关闭连接，让挂起的调用结束。Windows 上读取未结束时 Close 会等待，放到后台。
		_ = p.conn.Close()
		go func() { _ = p.stdout.Close() }()
	}
	p.handle.Release()
	s.afterExit(p)
	close(p.finished)
}

// afterExit 更新状态并依次调用 OnExit 回调。
func (s *Supervisor) afterExit(p *supProc) {
	s.mu.Lock()
	if s.proc == p {
		s.proc = nil
	}
	initialized, stopping := p.initialized, p.stopping
	if initialized {
		s.din.SessionListOK, s.din.SessionListError = false, ""
	}
	subs := slices.Clone(s.subs)
	at := s.clock.Now()
	s.mu.Unlock()
	if initialized {
		fields := []redact.Field{redact.Int("generation", int(p.gen)), redact.Int("exit_code", p.exitCode)}
		if stopping {
			s.log.Info(supMsgExited, fields...)
		} else {
			s.log.Warn(supMsgUnexpectedExit, fields...)
		}
	}
	ev := ProcessExit{
		Generation:  p.gen,
		Conn:        p.conn,
		Initialized: initialized,
		Unexpected:  !stopping,
		ExitCode:    p.exitCode,
		At:          at,
	}
	for _, sub := range subs {
		s.callExit(sub.fn, ev)
	}
}

// callExit 调用一个 OnExit 回调；回调 panic 时记录日志后继续，不影响其他回调与之后的启动。
func (s *Supervisor) callExit(fn func(ProcessExit), ev ProcessExit) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error(supMsgCallbackPanic, redact.String("panic", fmt.Sprint(r)))
		}
	}()
	fn(ev)
}

// stop 在关闭期限内结束进程（需求 4.12）：先关闭 stdin，期限的 2/5 处调用 Interrupt，4/5 处强制结束，再至多等待
// 剩余的 1/5（真实时间）让它退出。调用 Interrupt 之前的日志取自句柄的 InterruptMessage：各平台的 Interrupt 做的事
// 不同（Windows 上不发任何信号，优雅退出只靠已关闭的 stdin）。
func (s *Supervisor) stop(p *supProc) error {
	_ = p.stdin.Close()
	interruptAt, killAt := s.closeTimeout*2/5, s.closeTimeout*4/5
	t := s.clock.NewTimer(interruptAt)
	defer t.Stop()
	select {
	case <-p.exited:
		return nil
	case <-t.C():
	}
	s.log.Info(p.handle.InterruptMessage(), redact.Int("generation", int(p.gen)),
		redact.Duration("kill_after", killAt-interruptAt))
	if err := p.handle.Interrupt(); err != nil {
		s.log.Warn(supMsgSignalFailed, redact.Int("generation", int(p.gen)), redact.Err(err))
	}
	t.Reset(killAt - interruptAt)
	select {
	case <-p.exited:
		return nil
	case <-t.C():
	}
	s.log.Warn(supMsgForceKill, redact.Int("generation", int(p.gen)), redact.Duration("timeout", s.closeTimeout))
	s.kill(p)
	final := time.NewTimer(s.closeTimeout - killAt)
	defer final.Stop()
	select {
	case <-p.exited:
		return nil
	case <-final.C:
		s.log.Error(supMsgCloseFailed, redact.Int("generation", int(p.gen)))
		return errStillRunning
	}
}

// ---- stderr ----

// supStderrTail 保留 kiro-cli stderr 的最后几行（每行截断到 supTailLineBytes 字节），用于说明启动失败的原因，例如
// 不支持 V3 引擎时的参数错误。以管理员身份运行时固定输出的提权警告不保留。并发安全。
type supStderrTail struct {
	mu      sync.Mutex
	partial []byte
	lines   []string
	engine  bool // 出现过提到 agent-engine 的行
}

func (t *supStderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		part, rest, found := bytes.Cut(p, []byte{'\n'})
		if room := supTailLineBytes - len(t.partial); room > 0 {
			t.partial = append(t.partial, part[:min(len(part), room)]...)
		}
		if !found {
			break
		}
		t.endLineLocked()
		p = rest
	}
	return n, nil
}

// flush 处理最后一段没有换行符的内容。
func (t *supStderrTail) flush() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endLineLocked()
}

func (t *supStderrTail) endLineLocked() {
	line := strings.TrimSpace(strings.ToValidUTF8(string(t.partial), "\uFFFD"))
	t.partial = t.partial[:0]
	if line == "" || supElevatedWarning(line) {
		return
	}
	if strings.Contains(strings.ToLower(line), "agent-engine") {
		t.engine = true
	}
	t.lines = append(t.lines, line)
	if len(t.lines) > supTailLines {
		t.lines = t.lines[1:]
	}
}

// engineRejected 报告 stderr 是否提到了 --agent-engine：在返回 Initialize_Result 之前退出时，这表示 kiro-cli
// 不认识该参数或不支持 v3（旧版本的参数错误形如 error: unexpected argument '--agent-engine' found）。
func (t *supStderrTail) engineRejected() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.engine
}

// reason 返回最能说明失败原因的一行：第一个含 error 的行，没有时为最后一行。
func (t *supStderrTail) reason() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.lines {
		if strings.Contains(strings.ToLower(l), "error") {
			return l
		}
	}
	if len(t.lines) == 0 {
		return ""
	}
	return t.lines[len(t.lines)-1]
}

// supElevatedWarning 报告 line 是否是以管理员身份运行时固定输出的两行提权警告之一（docs/CONTRACT.md）。
func supElevatedWarning(line string) bool {
	return strings.HasPrefix(line, "Warning: Kiro CLI is running as Administrator") ||
		strings.HasPrefix(line, "Hide this warning:")
}
