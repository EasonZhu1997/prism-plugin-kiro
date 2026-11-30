package kiro

// 本文件实现 SessionManager（任务 15.1，设计 Session, Turn and Option State 与 Session Lease Release）的核心：
// 每个会话的使用计数与打开、关闭时机，按会话分发事件，以及关闭与进程退出的处理。Turn 见 session_turn.go，
// 审批见 session_approval.go，session/update 的处理与正文缓存见 session_update.go，Option_Catalog 见
// session_catalog.go。
//
// 使用计数（需求 9.6–9.8，设计 D2）：插件发起的 Active_Turn、进行中的读取（readHistoryStream 的初始读取、
// verifyVisibility）与需要加载的切换动作各持有一个 SessionLease。计数从 0 变 1 且会话未打开时以 replayLimit
// 加载，计数归零时立即 session/close，插件空闲时从不持有会话占用。rename、delete、listSessions、
// conversation.select、attachSession 与 subscribe 不经过 SessionManager，不计数。
//
// 锁（设计 Concurrency Model）：
//   - mu 保护全部状态，只短时持有；持有它时从不调用 Client 或适配器的回调。
//   - 每个会话一把发送锁：容量为 1 的通道，阻塞的获取者按到达顺序得到它（需求 10.9）。它串行化该会话的
//     session/load、session/close 与 session/prompt 的写出。计数只在持有发送锁时增加，因此关闭者拿到发送锁后
//     看到计数仍为 0 就可以关闭；等待发送锁期间计数又被取得时不关闭。Interrupt、ResolveApproval、查询方法与
//     事件回调从不获取发送锁。
//   - session/update 与 session/request_permission 的回调在连接的读取 goroutine 中执行：只更新状态并把事件放进
//     该会话的分发队列，从不阻塞，也不调用会发出请求的方法。每个会话的队列由一个按需启动的 goroutine 依次交给
//     SessionHooks：同一会话按到达顺序，不同会话互不影响（需求 5.7、6.7）。
//
// 进程退出（需求 4.8、4.11）：Kiro_ACP_Process 退出时连接关闭，挂起的调用以包装 ErrConnClosed 的错误结束。
// SessionManager 从自己发出的调用（session/prompt、session/new、session/load、session/close）观察到这种错误时，
// 把该进程上打开的会话视为已释放（占用随进程退出而释放）：清空打开状态与计数，之前取得的 SessionLease 失效
// （Release 不再计数、不发 session/close），之后的使用重新加载。为区分重启前后的进程，SessionManager 记录
// 进程代数 epoch：每观察到一次连接关闭加一，只清理在该代数及更早打开的会话。
//
// 日志约定：client.go 在 session/new、session/load 与 session/close 成功后各写一条同时含 method 与 session_id
// 的日志，真实冒烟据此判断会话的打开与关闭。本文件的日志从不同时含会话 ID 与这三个方法名（见 sessErrField）。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const (
	// DefaultTurnRetention 是 Turn 结束后终态记录的保留时长（需求 14.8）。
	DefaultTurnRetention = 30 * time.Minute
	// DefaultSessionCloseTimeout 是单次 session/close，以及收尾时以 cancelled 回复审批的等待上限。
	DefaultSessionCloseTimeout = 5 * time.Second
)

var (
	// ErrSessionBusy 表示会话已有插件发起的 Active_Turn（需求 10.8）；Prompt 返回的 *SessionBusyError 满足
	// errors.Is(err, ErrSessionBusy)。
	ErrSessionBusy = errors.New("该会话正在执行任务，请等待当前任务结束或先中断任务")
	// ErrLoadTimeout 表示没有在调用方的期限内打开会话（需求 10.6）：加载在后台继续，迟到打开的会话立即关闭。
	// 等待该会话的其他操作（例如更早的加载）超时也返回它。
	ErrLoadTimeout = errors.New("加载会话超时，Kiro CLI 没有在期限内打开该会话")
	// ErrSessionManagerClosed 表示 SessionManager 已关闭（adapter.close 或 stdin 关闭之后）。
	ErrSessionManagerClosed = errors.New("插件正在关闭，不再接受新的会话操作")

	errSessionReleased = errors.New("会话已随 Kiro CLI 进程退出而释放，请重试")
)

// SessionBusyError 表示会话已有插件发起的 Active_Turn，Prompt 没有写出新的 session/prompt。适配器在
// Extension_Method_List 含 _session/steer 时改用 steer 投递，否则返回 session_busy（需求 10.7、10.8）。
type SessionBusyError struct {
	SessionID string
	// RunID 是正在进行的 Turn 的 Run_ID。
	RunID string
}

// Error 返回中文提示。
func (e *SessionBusyError) Error() string { return ErrSessionBusy.Error() }

// Is 让 errors.Is(err, ErrSessionBusy) 成立。
func (e *SessionBusyError) Is(target error) bool { return target == ErrSessionBusy }

// 日志消息（中文常量）。会话 ID 放进 session_id 字段，错误经 sessErrField 记录。
const (
	msgSessCloseFailed   redact.Message = "关闭会话失败，已视为关闭"
	msgSessLateLoad      redact.Message = "会话加载超过期限后才完成，已立即关闭"
	msgSessLateNew       redact.Message = "新建会话超过期限后才完成，已立即关闭"
	msgSessConnLost      redact.Message = "Kiro CLI 进程已退出，该进程上打开的会话视为已释放"
	msgSessHookPanic     redact.Message = "会话事件回调异常，已恢复"
	msgSessApprovalReply redact.Message = "以 cancelled 回复审批失败"
	msgSessCancelFailed  redact.Message = "发送取消通知失败"
)

// SessionManagerConfig 是 NewSessionManager 的配置。
type SessionManagerConfig struct {
	// Client 是 Kiro ACP 客户端，必填。NewSessionManager 设置它的 OnSessionUpdate 与 OnPermissionRequest 回调，
	// 因此必须在首个 session/new 或 session/load 之前构造（需求 4.4），之后也不要再替换这两个回调。
	Client Client
	// Logger 写中文运行日志；nil 时用 redact.DefaultLogger()。
	Logger *redact.Logger
	// Now 返回当前时间，用于 Turn 与审批的时间戳以及终态记录的保留期；nil 时用 time.Now。
	Now func() time.Time
	// ReplayLimit 是 session/load 的 _meta.kiro.replayLimit；不大于 0 时用 DefaultReplayLimit。
	ReplayLimit int
	// TurnRetention 是终态记录的保留时长；不大于 0 时用 DefaultTurnRetention（30 分钟）。
	TurnRetention time.Duration
	// CloseTimeout 是单次 session/close 与收尾时回复审批的等待上限；不大于 0 时用 DefaultSessionCloseTimeout。
	CloseTimeout time.Duration
}

// SessionHooks 是 SessionManager 交给适配器的回调（任务 19.x、21.1、22.x、26.x），以 SetHooks 设置；为 nil 的
// 字段不调用。同一会话的回调在该会话的分发 goroutine 中按事件发生的顺序依次调用，不同会话互不阻塞。回调可以
// 调用 SessionManager 的方法，但应尽快返回（同一会话的后续事件要等它返回），并且不得等待同一会话的 Turn.Done
// （Turn 的收尾也在这个 goroutine 中进行）。回调中的 panic 被恢复并记录日志。
type SessionHooks struct {
	// Update 收到每条实时 session/update（不含回放，需求 13.5）：进度事件、目录变化事件与历史流的实时部分。
	Update func(LiveUpdate)
	// TurnEnded 在插件发起的 Turn 结束时调用一次，参数与 Turn.Record() 相同（需求 13.10、14.1）：适配器据此推送与
	// waitForRun 返回值相同的终态事件。在 Prompt_Acknowledgement 之前以错误结束、错误已由 Prompt 返回给调用方的
	// Turn（TurnRecord.Refused）不调用。之后 SessionManager 以 cancelled 收敛该 Turn 仍待处理的审批，再释放计数。
	TurnEnded func(TurnRecord)
	// ApprovalRequested 在收到 Approval_Request 时调用（需求 16.1）：适配器据此推送 approval.required。
	ApprovalRequested func(Approval)
	// ApprovalSettled 在审批离开待处理列表时调用，每个审批恰好一次：ResolveApproval 回复、中断、Turn 结束、会话
	// 关闭、Close 或进程退出（需求 16.4、16.8、16.9）。适配器据此推送 approval.resolve，不必在 resolveApproval
	// 中另外推送。
	ApprovalSettled func(ApprovalSettlement)
	// CatalogChanged 在 session/load 返回后、该会话的当前选择或 Option_Catalog 与加载前不同（包括加载前从未得到过
	// 目录）时调用（需求 13.11）：适配器据此推送带 detail_snapshot 的事件（没有已受理的插件 Turn 时为 session.info，
	// 设计决定 D13）。实时的 config_option_update 与 current_mode_update 经 Update 送达，LiveUpdate.CatalogChanged
	// 说明它是否改变了目录。
	CatalogChanged func(CatalogChange)
}

// SessionManager 维护插件在 Kiro_ACP_Process 中打开的会话（Loaded_Session）与使用计数、每个会话至多一个由插件
// 发起的 Active_Turn 与 Run_ID、待处理的 Approval_Request、回放与 Synthetic_Closure 的标注，以及按会话缓存的
// Option_Catalog（设计 Session, Turn and Option State）。并发安全。
type SessionManager struct {
	client       Client
	log          *redact.Logger
	now          func() time.Time
	replayLimit  int
	retention    time.Duration
	closeTimeout time.Duration
	runBase      string // Run_ID 的随机前缀，插件重启后也不重复

	// ctx 是 SessionManager 的生命周期：后台的 session/load 与 session/new 用它，不随调用方的期限提前结束，
	// Close 时取消。
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	hooks     SessionHooks
	closed    bool
	epoch     uint64 // 进程代数，见文件开头
	runSeq    uint64
	sessions  map[string]*sessState
	turns     map[string]*Turn         // 进行中与保留期内的 Turn，键为 Run_ID
	ended     []*Turn                  // 已结束的 Turn，按结束先后，用于清理过期记录
	approvals map[string]*sessApproval // 待处理的审批，键为 RequestID（approval_request_id）
	latest    sessCatalog              // 最近一次得到的目录，供草稿使用
}

// sessState 是一个会话的状态。会话的状态一经创建就一直保留（Option_Catalog 在会话关闭后仍要使用）。
type sessState struct {
	id string
	// lock 是发送锁：容量为 1 的通道，阻塞的获取者按先后顺序得到它。
	lock chan struct{}

	// 以下字段由 SessionManager.mu 保护。
	count      int    // 使用计数
	opened     bool   // Loaded_Session：已在当前进程中打开且尚未关闭
	openedVia  string // MethodSessionNew 或 MethodSessionLoad
	openEpoch  uint64 // 打开时的进程代数
	resetEpoch uint64 // 进程退出后清空计数时的代数：更早取得的 SessionLease 失效
	loading    bool   // session/load 进行中：此时到达的更新都是回放（需求 13.5）
	catalog    sessCatalog
	transcript []TranscriptEntry // 会话打开期间缓存的正文：回放条目总在前面
	replayN    int               // transcript 开头的回放条目数
	window     *ReplayWindow     // 最近一次加载响应的 _meta.replayWindow
	active     *Turn             // 由插件发起的 Active_Turn
	latest     *Turn             // 最近一次由插件发起的 Turn
	approvals  []*sessApproval   // 待处理的审批，按到达顺序

	queue    []func(SessionHooks) // 分发队列
	draining bool                 // 分发 goroutine 正在运行
}

func (s *sessState) unlock() { <-s.lock }

// resetTranscriptLocked 清空缓存的正文与回放窗口（重新加载、关闭或进程退出时）。调用方持有 SessionManager.mu。
func (s *sessState) resetTranscriptLocked() {
	s.transcript, s.replayN, s.window = nil, 0, nil
}

// SessionLease 是会话的一个使用计数（设计 Session Lease Release）。持有期间会话保持为 Loaded_Session；Release
// 可重复调用，只有第一次生效，计数归零时立即 session/close。进程退出后它失效：Release 不再计数，也不发
// session/close（占用已随进程释放）。
type SessionLease struct {
	m        *SessionManager
	s        *sessState
	epoch    uint64
	released atomic.Bool
}

// SessionID 返回计数所属的会话。
func (l *SessionLease) SessionID() string { return l.s.id }

// Release 释放这个计数；计数归零时在发送锁下 session/close，返回时关闭已完成（session/close 出错时记录中文日志
// 并视为已关闭）。可重复调用，nil 也可以调用。
func (l *SessionLease) Release() {
	if l == nil || !l.released.CompareAndSwap(false, true) {
		return
	}
	l.m.release(l)
}

// sessLoadOp 是一次进行中的 session/load。
type sessLoadOp struct {
	s          *sessState
	done       chan struct{}
	epoch      uint64        // 开始时的进程代数
	hadCatalog bool          // 加载前是否已有目录
	before     OptionCatalog // 加载前的目录与当前选择（需求 13.11）

	// 以下字段由 SessionManager.mu 保护；done 关闭之后只读。
	finished  bool
	abandoned bool // 调用方已放弃等待：加载完成后由后台关闭迟到打开的会话并释放发送锁
	err       error
}

// sessNewOp 是一次进行中的 session/new。
type sessNewOp struct {
	done  chan struct{}
	epoch uint64

	// 以下字段由 SessionManager.mu 保护；done 关闭之后只读。
	finished  bool
	abandoned bool
	cfg       SessionConfig
	lease     *SessionLease
	err       error
}

// NewSessionManager 返回使用 cfg.Client 的 SessionManager，并设置 Client 的 session/update 与
// session/request_permission 回调。cfg.Client 不能为 nil。
func NewSessionManager(cfg SessionManagerConfig) *SessionManager {
	if cfg.Client == nil {
		panic("kiro.NewSessionManager：Client 不能为 nil")
	}
	m := &SessionManager{
		client:       cfg.Client,
		log:          cfg.Logger,
		now:          cfg.Now,
		replayLimit:  cfg.ReplayLimit,
		retention:    cfg.TurnRetention,
		closeTimeout: cfg.CloseTimeout,
		epoch:        1,
		sessions:     map[string]*sessState{},
		turns:        map[string]*Turn{},
		approvals:    map[string]*sessApproval{},
	}
	if m.log == nil {
		m.log = redact.DefaultLogger()
	}
	if m.now == nil {
		m.now = time.Now
	}
	if m.replayLimit <= 0 {
		m.replayLimit = DefaultReplayLimit
	}
	if m.retention <= 0 {
		m.retention = DefaultTurnRetention
	}
	if m.closeTimeout <= 0 {
		m.closeTimeout = DefaultSessionCloseTimeout
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	m.runBase = "run-" + hex.EncodeToString(b[:]) + "-"
	m.ctx, m.cancel = context.WithCancel(context.Background())
	cfg.Client.OnSessionUpdate(m.onSessionUpdate)
	cfg.Client.OnPermissionRequest(m.onPermissionRequest)
	return m
}

// SetHooks 设置交给适配器的回调，替换之前的设置。之后才进入分发的事件使用新的回调。
func (m *SessionManager) SetHooks(h SessionHooks) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hooks = h
}

// ---- 使用计数 ----

// Acquire 为读取或需要加载的动作取得会话的一个使用计数（readHistoryStream 的初始读取、verifyVisibility、
// model.switch 等，需求 9.7、9.8）。会话未打开时在发送锁下以 replayLimit 调用 session/load，cwd 必须是该会话在
// session/list 中记录的工作目录（需求 9.3）；会话已打开（例如有插件发起的 Active_Turn）时只增加计数，不重复加载。
//
// ctx 约束等待发送锁与加载的时间（适配器传入 Hub_Response_Deadline）。加载未在 ctx 结束前完成时返回包装了
// ErrLoadTimeout 的错误：加载在后台继续，迟到打开的会话立即关闭（需求 10.6）。用完必须调用 SessionLease.Release。
func (m *SessionManager) Acquire(ctx context.Context, sessionID, cwd string) (*SessionLease, error) {
	if sessionID == "" {
		return nil, errEmptySessionID
	}
	s, err := m.stateForUse(sessionID)
	if err != nil {
		return nil, err
	}
	if err := m.lockSession(ctx, s); err != nil {
		return nil, err
	}
	lease, handedOff, err := m.openLocked(ctx, s, cwd)
	if !handedOff {
		s.unlock()
	}
	return lease, err
}

// NewSession 以 req 调用 session/new，把新会话登记为 Loaded_Session，并返回它的 SessionConfig 与一个使用计数：
// 新建会话的计数从 session/new 开始（需求 9.6、12.5）。调用方在首个 Turn 写出之后（Prompt 另取该 Turn 的计数）或
// 首条消息未能发出时释放它，计数归零即 session/close。ctx 约束等待的时间：session/new 在后台继续，期限之后才
// 创建成功的会话立即关闭。
func (m *SessionManager) NewSession(ctx context.Context, req NewSessionParams) (SessionConfig, *SessionLease, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return SessionConfig{}, nil, ErrSessionManagerClosed
	}
	op := &sessNewOp{done: make(chan struct{}), epoch: m.epoch}
	m.mu.Unlock()

	go m.runNew(op, req)
	select {
	case <-op.done:
	case <-ctx.Done():
		m.mu.Lock()
		if !op.finished {
			op.abandoned = true
			m.mu.Unlock()
			return SessionConfig{}, nil, fmt.Errorf("新建会话超时，Kiro CLI 没有在期限内返回（%w）", ctx.Err())
		}
		m.mu.Unlock()
		<-op.done
	}
	return op.cfg, op.lease, op.err
}

func (m *SessionManager) runNew(op *sessNewOp, req NewSessionParams) {
	cfg, err := m.client.SessionNew(m.ctx, req)
	var s *sessState
	var loss sessConnLoss
	closeNow := false
	m.mu.Lock()
	op.finished = true
	abandoned := op.abandoned
	if err == nil {
		s = m.stateLocked(cfg.SessionID)
		s.opened, s.openedVia, s.openEpoch = true, MethodSessionNew, m.epoch
		s.resetTranscriptLocked()
		m.setCatalogLocked(s, cfg.Modes, cfg.ConfigOptions)
		switch {
		case abandoned:
			closeNow = true
		case m.closed:
			closeNow, err = true, ErrSessionManagerClosed
		default:
			op.lease = m.leaseLocked(s)
		}
	} else if errors.Is(err, ErrConnClosed) {
		loss = m.connLostLocked(op.epoch)
	}
	op.cfg, op.err = cfg, err
	m.mu.Unlock()
	m.logConnLoss(loss)
	close(op.done)
	if !closeNow {
		return
	}
	if abandoned {
		m.log.Info(msgSessLateNew, redact.String("session_id", s.id))
	}
	// 新会话的 ID 只有这里知道，发送锁必然空闲。
	s.lock <- struct{}{}
	m.closeLocked(context.Background(), s, true)
	s.unlock()
}

// stateForUse 返回会话的状态（没有时创建）；SessionManager 已关闭时返回 ErrSessionManagerClosed。
func (m *SessionManager) stateForUse(id string) (*sessState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrSessionManagerClosed
	}
	return m.stateLocked(id), nil
}

func (m *SessionManager) stateLocked(id string) *sessState {
	s := m.sessions[id]
	if s == nil {
		s = &sessState{id: id, lock: make(chan struct{}, 1)}
		m.sessions[id] = s
	}
	return s
}

// lockSession 取得 s 的发送锁；ctx 先结束时返回包装了 ErrLoadTimeout 的错误，SessionManager 关闭时返回
// ErrSessionManagerClosed。
func (m *SessionManager) lockSession(ctx context.Context, s *sessState) error {
	select {
	case s.lock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w：该会话的其他操作尚未完成（%w）", ErrLoadTimeout, ctx.Err())
	case <-m.ctx.Done():
		return ErrSessionManagerClosed
	}
}

// openLocked 在持有 s 的发送锁时确保会话已打开，并为调用方登记一个使用计数。会话未打开时在后台以 m.ctx 调用
// session/load（不随 ctx 提前结束，迟到的响应不会被丢弃），并等待加载完成或 ctx 结束。ctx 先结束时返回包装了
// ErrLoadTimeout 的错误，handedOff 为 true：发送锁交给后台加载，调用方不得再解锁；加载完成后由后台关闭迟到
// 打开的会话并解锁。
func (m *SessionManager) openLocked(ctx context.Context, s *sessState, cwd string) (lease *SessionLease, handedOff bool, err error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, false, ErrSessionManagerClosed
	}
	if s.opened {
		lease = m.leaseLocked(s)
		m.mu.Unlock()
		return lease, false, nil
	}
	if strings.TrimSpace(cwd) == "" {
		m.mu.Unlock()
		return nil, false, errors.New("加载会话需要该会话在会话列表中记录的工作目录（cwd）")
	}
	op := &sessLoadOp{s: s, done: make(chan struct{}), epoch: m.epoch, hadCatalog: s.catalog.ok, before: s.catalog.derive()}
	s.loading = true
	s.resetTranscriptLocked()
	m.mu.Unlock()

	go m.runLoad(op, cwd)
	select {
	case <-op.done:
	case <-ctx.Done():
		m.mu.Lock()
		if !op.finished {
			op.abandoned = true
			m.mu.Unlock()
			return nil, true, fmt.Errorf("%w（%w）", ErrLoadTimeout, ctx.Err())
		}
		m.mu.Unlock()
		<-op.done
	}
	if op.err != nil {
		return nil, false, op.err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		m.closeLocked(context.Background(), s, true)
		return nil, false, ErrSessionManagerClosed
	}
	if !s.opened {
		m.mu.Unlock()
		return nil, false, errSessionReleased
	}
	lease = m.leaseLocked(s)
	m.mu.Unlock()
	return lease, false, nil
}

// runLoad 执行一次 session/load。加载返回之前收到的更新都已按回放记入正文（session_update.go）；成功后记下
// 目录、replayWindow 与打开状态，目录或当前选择与加载前不同时排入 CatalogChanged（需求 13.11）。
func (m *SessionManager) runLoad(op *sessLoadOp, cwd string) {
	s := op.s
	res, err := m.client.SessionLoad(m.ctx, LoadSessionParams{SessionID: s.id, Cwd: cwd, ReplayLimit: m.replayLimit})
	var loss sessConnLoss
	m.mu.Lock()
	s.loading = false
	op.finished, op.err = true, err
	if err == nil {
		s.opened, s.openedVia, s.openEpoch = true, MethodSessionLoad, m.epoch
		s.window = res.ReplayWindow
		m.setCatalogLocked(s, res.Modes, res.ConfigOptions)
		if after := s.catalog.derive(); !op.hadCatalog || !sessCatalogEqual(op.before, after) {
			change := CatalogChange{SessionID: s.id, Catalog: after}
			m.enqueueLocked(s, func(h SessionHooks) {
				if h.CatalogChanged != nil {
					h.CatalogChanged(change)
				}
			})
		}
	} else {
		s.resetTranscriptLocked()
		if errors.Is(err, ErrConnClosed) {
			loss = m.connLostLocked(op.epoch)
		}
	}
	abandoned := op.abandoned
	closeNow := abandoned && err == nil && s.count == 0
	m.mu.Unlock()
	m.logConnLoss(loss)
	close(op.done)
	if !abandoned {
		return
	}
	if closeNow {
		m.log.Info(msgSessLateLoad, redact.String("session_id", s.id))
		m.closeLocked(context.Background(), s, false)
	}
	s.unlock()
}

func (m *SessionManager) leaseLocked(s *sessState) *SessionLease {
	s.count++
	return &SessionLease{m: m, s: s, epoch: m.epoch}
}

// release 减少计数；归零且会话仍打开时在发送锁下关闭。
func (m *SessionManager) release(l *SessionLease) {
	s := l.s
	m.mu.Lock()
	if l.epoch < s.resetEpoch || s.count <= 0 {
		m.mu.Unlock() // 进程退出后失效的计数
		return
	}
	s.count--
	closeNow := s.count == 0 && s.opened
	m.mu.Unlock()
	if !closeNow {
		return
	}
	if err := m.lockSession(context.Background(), s); err != nil {
		return // 只在 SessionManager 关闭时发生：Close 会关闭全部会话
	}
	m.closeLocked(context.Background(), s, false)
	s.unlock()
}

// closeLocked 在持有 s 的发送锁时关闭会话：force 为 false 时只在计数仍为 0 时关闭（等待发送锁期间计数又被取得时
// 不关闭）。关闭之前以 cancelled 回复该会话仍待处理的审批（正常情况下没有）。session/close 出错时记录中文日志并
// 视为已关闭；进程未运行时 SessionClose 直接返回 nil（占用已随进程释放）。
func (m *SessionManager) closeLocked(ctx context.Context, s *sessState, force bool) {
	m.mu.Lock()
	if !s.opened || (!force && s.count > 0) {
		m.mu.Unlock()
		return
	}
	epoch := m.epoch
	orphans := m.takeApprovalsLocked(s, nil)
	m.mu.Unlock()

	cctx, cancel := context.WithTimeout(ctx, m.closeTimeout)
	defer cancel()
	if len(orphans) > 0 {
		m.settleQueued(s, m.replyCancelled(cctx, orphans, SettleSessionClosed))
	}
	err := m.client.SessionClose(cctx, s.id)

	var loss sessConnLoss
	m.mu.Lock()
	s.opened = false
	s.resetTranscriptLocked()
	if err != nil && errors.Is(err, ErrConnClosed) {
		loss = m.connLostLocked(epoch)
	}
	m.mu.Unlock()
	m.logConnLoss(loss)
	if err != nil {
		m.log.Warn(msgSessCloseFailed, redact.String("session_id", s.id), sessErrField(err))
	}
}

// sessConnLoss 是 connLostLocked 的结果，由调用方在释放 mu 之后记录日志（持有 mu 时不写日志）。
type sessConnLoss struct {
	handled  bool
	released int
}

func (m *SessionManager) logConnLoss(l sessConnLoss) {
	if l.handled && l.released > 0 {
		m.log.Warn(msgSessConnLost, redact.Int("sessions", l.released))
	}
}

// ProcessExited 告诉 SessionManager 当前的 Kiro_ACP_Process 已经退出（任务 27.1 把它接到 Supervisor.OnExit）：该进程
// 上打开的会话随之释放占用，清空打开状态与计数，之前取得的 SessionLease 失效，之后的使用重新加载。进行中的 Turn 由
// 各自 prompt 的连接关闭错误以 failed 结束（需求 4.8）。
//
// 不调用它也能工作：SessionManager 从自己发出的调用观察到连接关闭时同样处理（见文件开头）。接上它还能覆盖进程在
// 没有进行中请求时退出、之后又启动了新进程的情形。它只改内存状态、不发请求，可以在 Supervisor.OnExit 的回调中同步
// 调用（该回调返回之前不会启动下一个进程）。
func (m *SessionManager) ProcessExited() {
	m.mu.Lock()
	loss := m.connLostLocked(m.epoch)
	m.mu.Unlock()
	m.logConnLoss(loss)
}

// connLostLocked 在观察到开始于进程代数 epoch 的调用因连接关闭而失败时调用：该进程已退出，在它上面打开的会话
// 随之释放占用。同一次退出只处理一次（epoch 已经过时则忽略）。仍待处理的审批无法再回复，以 process_exited 收敛。
// 进行中的 Turn 不在这里结束：它的 prompt 同样以连接关闭的错误结束，由 awaitTurn 以 failed 收尾。
func (m *SessionManager) connLostLocked(epoch uint64) sessConnLoss {
	if epoch != m.epoch {
		return sessConnLoss{}
	}
	m.epoch++
	released := 0
	for _, s := range m.sessions {
		if !s.opened || s.openEpoch > epoch {
			continue
		}
		s.opened = false
		s.count = 0
		s.resetEpoch = m.epoch
		s.resetTranscriptLocked()
		if list := m.takeApprovalsLocked(s, nil); len(list) > 0 {
			settled := make([]ApprovalSettlement, 0, len(list))
			for _, a := range list {
				settled = append(settled, ApprovalSettlement{Approval: a, Outcome: CancelledOutcome(), Reason: SettleProcessExited})
			}
			m.settleQueuedLocked(s, settled)
		}
		released++
	}
	return sessConnLoss{handled: true, released: released}
}

// Close 在 adapter.close 或插件 stdin 关闭时调用（需求 4.12）：之后的 Acquire、NewSession 与 Prompt 返回
// ErrSessionManagerClosed，后台的加载随之放弃；以 cancelled 回复全部待处理审批，对每个 Active_Turn 发送
// session/cancel，再对每个 Loaded_Session 调用 session/close（不论计数）。ctx 约束整个过程，可重复调用。
// 结束 Kiro_ACP_Process 由 Supervisor 负责；之后到达的 Turn 结束照常收尾并调用回调。
func (m *SessionManager) Close(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	type pendingList struct {
		s    *sessState
		list []Approval
	}
	var pending []pendingList
	var cancels []string
	var open []*sessState
	for _, id := range sessSortedKeys(m.sessions) {
		s := m.sessions[id]
		if list := m.takeApprovalsLocked(s, nil); len(list) > 0 {
			pending = append(pending, pendingList{s, list})
		}
		if t := s.active; t != nil {
			if t.handle != nil {
				cancels = append(cancels, s.id)
			} else {
				t.cancelPending = true
			}
		}
		if s.opened {
			open = append(open, s)
		}
	}
	m.mu.Unlock()
	m.cancel()

	var mu sync.Mutex
	var errs []error
	addErr := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		errs = append(errs, err)
	}
	for _, p := range pending {
		m.settleQueued(p.s, m.replyCancelled(ctx, p.list, SettleManagerClosed))
	}
	for _, id := range cancels {
		if err := m.client.Cancel(ctx, id); err != nil {
			addErr(err)
		}
	}
	var wg sync.WaitGroup
	for _, s := range open {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case s.lock <- struct{}{}:
			case <-ctx.Done():
				addErr(fmt.Errorf("关闭会话时等待该会话的其他操作超时：%w", ctx.Err()))
				return
			}
			m.closeLocked(ctx, s, true)
			s.unlock()
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// ---- 查询 ----

// IsOpen 报告会话是否是 Loaded_Session（已在当前进程中打开且尚未关闭）。
func (m *SessionManager) IsOpen(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[sessionID]
	return s != nil && s.opened
}

// Usage 返回会话当前的使用计数。
func (m *SessionManager) Usage(sessionID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.sessions[sessionID]; s != nil {
		return s.count
	}
	return 0
}

// OpenSessions 返回当前的 Loaded_Session，按会话 ID 排序。
func (m *SessionManager) OpenSessions() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, id := range sessSortedKeys(m.sessions) {
		if m.sessions[id].opened {
			out = append(out, id)
		}
	}
	return out
}

// ---- 分发 ----

// enqueueLocked 把 fn 放进 s 的分发队列；队列空闲时启动分发 goroutine。调用方持有 m.mu。
func (m *SessionManager) enqueueLocked(s *sessState, fn func(SessionHooks)) {
	s.queue = append(s.queue, fn)
	if !s.draining {
		s.draining = true
		go m.drain(s)
	}
}

// drain 依次执行 s 的分发队列，队列为空时退出；每项执行时使用当时的回调设置。
func (m *SessionManager) drain(s *sessState) {
	for {
		m.mu.Lock()
		if len(s.queue) == 0 {
			s.queue = nil
			s.draining = false
			m.mu.Unlock()
			return
		}
		fn := s.queue[0]
		s.queue[0] = nil
		s.queue = s.queue[1:]
		h := m.hooks
		m.mu.Unlock()
		m.callHook("dispatch", func() { fn(h) })
	}
}

// callHook 调用 fn 并恢复其中的 panic，避免适配器的回调异常让分发停住。
func (m *SessionManager) callHook(name string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			// 只记录 panic 值的类型：值本身可能带消息正文。
			m.log.Error(msgSessHookPanic, redact.String("hook", name), redact.String("panic_type", fmt.Sprintf("%T", r)))
		}
	}()
	fn()
}

// ---- 辅助 ----

// sessErrField 返回描述 err 的日志字段。错误文本可能含 session/new、session/load 或 session/close（ACPError 的
// 文本带方法名），与 session_id 写在同一行会被真实冒烟误判为会话的打开或关闭（见文件开头的日志约定），因此
// 这类错误只记录分类。
func sessErrField(err error) redact.Field {
	if err == nil {
		return redact.Field{}
	}
	text := err.Error()
	for _, method := range []string{MethodSessionNew, MethodSessionLoad, MethodSessionClose} {
		if strings.Contains(text, method) {
			return redact.String("error_kind", string(ClassifyError(err)))
		}
	}
	return redact.Err(err)
}

func sessSortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sessChanClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
