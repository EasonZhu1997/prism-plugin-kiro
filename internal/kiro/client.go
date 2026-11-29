package kiro

// 本文件实现设计 ACP Client Interface 中的 Client 接口与它的真实实现 ACPClient。
//
// ACPClient 不启动进程：它经 ConnProvider（任务 14.1 的 Supervisor）取得已完成 initialize 的连接，
// 在首次使用某个连接之前为它注册 session/update 与 session/request_permission 的处理器（需求 4.4；
// 进程重启后的新连接同样如此），发送前按 Initialize_Result 与 Extension_Method_List 检查方法已公布
// （需求 5.6，未公布时返回中文错误且不发送），并把 Kiro CLI 返回的 -32000 错误映射为可识别的错误类型
// （acperror.go）。
//
// 日志约定：SessionNew、SessionLoad 与 SessionClose 成功后各写一条中文 INFO 日志，字段固定为 method
// （session/new、session/load、session/close）与 session_id。真实冒烟（conformance/real_smoke.py）在
// stderr 中按“同一行同时含会话 ID 与这三个方法名之一”判断会话的打开与关闭，确认会话用完后都已关闭；
// 因此字段名与取值不能改，本文件的其他日志也不同时写会话 ID 与这三个方法名。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// Client 是适配器使用的 Kiro ACP 客户端（设计 ACP Client Interface）。Adapter 不直接读写管道，
// 只依赖这个接口；真实实现为 ACPClient。
type Client interface {
	// 诊断与生命周期

	// EnsureStarted 启动或复用 Kiro_ACP_Process，返回它的 Initialize_Result。
	EnsureStarted(ctx context.Context) (InitializeResult, error)
	// Initialized 返回当前进程的 Initialize_Result；尚未完成 initialize 时 ok 为 false。不启动进程。
	Initialized() (InitializeResult, bool)
	// Diagnostic 返回诊断快照（state、code、facts 等）。
	Diagnostic() pluginbridge.Diagnostic

	// 标准 ACP

	// SessionList 不带 cwd 调用 session/list，沿 nextCursor 读完全部分页（需求 8.1）。
	SessionList(ctx context.Context) ([]SessionSummary, error)
	// SessionNew 调用 session/new，只在 _meta.kiro 中传入明确选择的 modeId、modelId 与 effortLevel。
	SessionNew(ctx context.Context, req NewSessionParams) (SessionConfig, error)
	// SessionLoad 以 session/list 记录的 cwd、空 mcpServers 与 _meta.kiro.replayLimit 调用 session/load，
	// 结果保留所请求的 sessionId（需求 9.3）。
	SessionLoad(ctx context.Context, req LoadSessionParams) (LoadResult, error)
	// SessionClose 调用 session/close，释放会话占用（需求 9.6–9.8）。
	SessionClose(ctx context.Context, sessionID string) error
	// Prompt 写出 session/prompt（内容字段名为 prompt）后立即返回句柄，句柄在受理、响应或错误上收敛。
	Prompt(ctx context.Context, sessionID string, prompt []ContentBlock) (PromptHandle, error)
	// Cancel 发送 session/cancel 通知。
	Cancel(ctx context.Context, sessionID string) error
	// SetMode 调用 session/set_mode。
	SetMode(ctx context.Context, sessionID, modeID string) error
	// SetConfigOption 调用 session/set_config_option，configID 为 model、effortLevel 或 autopilot。
	SetConfigOption(ctx context.Context, sessionID, configID, value string) error
	// RespondPermission 回复 Approval_Request，只含 outcome（selected 加 optionId，或 cancelled），不附 consent。
	RespondPermission(ctx context.Context, requestID string, outcome PermissionOutcome) error

	// 更新与审批（在首个 session/new 或 session/load 之前注册）

	// OnSessionUpdate 设置 session/update 的回调。
	OnSessionUpdate(fn func(sessionID string, update SessionUpdate))
	// OnPermissionRequest 设置 Approval_Request 的回调；回复由调用方经 RespondPermission 决定。
	OnPermissionRequest(fn func(req ApprovalRequest))

	// Kiro 扩展（只在 Extension_Method_List 公布时调用）

	// ExtensionMethods 返回当前进程的 Extension_Method_List。
	ExtensionMethods() []string
	// Steer 调用 _session/steer（3.7.0 不公布，形状为 CONTRACT 的推测）。
	Steer(ctx context.Context, sessionID, text string) error
	// RenameSession 调用 _kiro/session/rename，不需要加载会话。
	RenameSession(ctx context.Context, sessionID, title string) error
	// DeleteSession 调用标准 session/delete 或扩展 _kiro/session/delete，不需要加载会话。
	DeleteSession(ctx context.Context, sessionID string) error
	// ReadHistory 以非空 beforeMessageID 调用 _kiro/session/history，返回 updates、hasMore 与 oldestLoadedMessageId。
	ReadHistory(ctx context.Context, sessionID, beforeMessageID string, limit int) (HistoryPage, error)
}

// 编译期确认真实实现与接口同步。
var _ Client = (*ACPClient)(nil)

// PromptHandle 跟踪一次已写出的 session/prompt。Turn 只在 Done 关闭时结束（需求 14.2）：session_info_update
// （包括 turn_end）只是进度。
type PromptHandle interface {
	// SessionID 返回 prompt 所属的会话。
	SessionID() string
	// Acked 在 Prompt_Acknowledgement 时关闭：写出 prompt 之后同一 sessionId 上第一条表明受理的更新
	// （见 SessionUpdate.AcknowledgesPrompt），或成功响应，以先到者为准。prompt 在受理之前以错误结束
	// （例如 SessionHeldElsewhereError）时它不会关闭。
	Acked() <-chan struct{}
	// Done 在响应或错误到达、或连接关闭时关闭。Done 关闭之前到达的该会话更新都已交给 OnSessionUpdate 的回调。
	Done() <-chan struct{}
	// Result 返回 stopReason 或已分类的错误；Done 关闭之前调用时返回错误。
	Result() (PromptResult, error)
	// Wait 等待 Done 并返回 Result；ctx 先结束时返回包装了 ctx.Err() 的错误，prompt 不受影响。
	Wait(ctx context.Context) (PromptResult, error)
}

// ConnProvider 提供已完成 initialize 的 ACP 连接，由任务 14.1 的 Supervisor 实现：它独占 Kiro_ACP_Process，
// 负责定位、以固定参数启动、initialize、退避重启与诊断。ACPClient 只经它取得连接，从不自己启动进程。
type ConnProvider interface {
	// Conn 返回当前进程上已初始化的连接及其 Initialize_Result；进程未启动或已退出时按 Supervisor 的规则
	// 启动，直到 initialize 完成、启动失败或 ctx 结束。
	Conn(ctx context.Context) (*Conn, InitializeResult, error)
	// Current 返回当前已初始化的连接，不启动进程；没有时 ok 为 false。
	Current() (conn *Conn, init InitializeResult, ok bool)
	// Diagnostic 返回诊断快照（任务 13.2 的映射）。
	Diagnostic() pluginbridge.Diagnostic
}

// CallObserver 可以由 ConnProvider 一并实现：ACPClient 每次经连接调用请求方法之后（包括 session/prompt 的
// 响应或错误到达时；因方法未公布或参数无效而没有调用的不算），以方法名与已分类的错误（成功时为 nil）调用
// ObserveCall，诊断据此判断“最近一次 session/list 成功”（需求 7.3）与“需要认证”（需求 4.6，见 ClassifyError）。
// 错误也可能是 ctx 结束或连接关闭。在发起调用的 goroutine（prompt 为等待响应的 goroutine）中同步调用，必须很快返回。
type CallObserver interface {
	ObserveCall(method string, err error)
}

// ClientOptions 是 NewACPClient 的可选参数。
type ClientOptions struct {
	// Logger 写中文运行日志；nil 时用 redact.DefaultLogger()。
	Logger *redact.Logger
}

// maxListPages 是 session/list 分页的上限，防止异常的游标让读取无限进行。
const maxListPages = 1000

// 日志消息。会话打开与关闭的三条消息配合 method 与 session_id 字段使用（见文件开头的日志约定）。
const (
	msgSessionNew          redact.Message = "已新建会话"
	msgSessionLoad         redact.Message = "已加载会话"
	msgSessionClose        redact.Message = "已关闭会话"
	msgBadUpdate           redact.Message = "丢弃无法解析的 ACP 会话更新通知"
	msgBadPermission       redact.Message = "无法解析 Kiro CLI 的审批请求，已以 -32602 回复"
	msgNoPermissionHandler redact.Message = "没有审批处理器，已以 cancelled 回复 Kiro CLI 的审批请求"
)

var (
	errEmptySessionID = errors.New("会话 ID 不能为空")
	errNoConn         = errors.New("Kiro CLI 尚未就绪：没有可用的 ACP 连接")
	errPromptPending  = errors.New("Kiro CLI 尚未结束这次 prompt")
)

// ACPClient 是 Client 的真实实现，并发安全。
//
// session/update 与 session/request_permission 的回调在连接的读取 goroutine 中按到达顺序同步调用：必须很快
// 返回，且不得在其中调用 ACPClient 中会发出请求的方法（否则读取停止、等不到响应）；在审批回调中调用
// RespondPermission 是安全的，回复在后台写出。
type ACPClient struct {
	provider ConnProvider
	log      *redact.Logger
	permBase string // 审批请求 ID 的随机前缀，插件重启后也不重复

	mu       sync.Mutex
	attached map[*Conn]bool // 已注册处理器的连接
	onUpdate func(sessionID string, update SessionUpdate)
	onPerm   func(req ApprovalRequest)
	perms    map[string]*pendingPermission // 键为 ApprovalRequest.RequestID
	permSeq  uint64
	prompts  map[string][]*promptCall // 进行中的 prompt，按会话与写出顺序
}

// pendingPermission 是尚未回复的 Approval_Request。
type pendingPermission struct {
	req     *InboundRequest
	conn    *Conn
	options []PermissionOption
}

// NewACPClient 返回经 provider 取得连接的 ACPClient。provider 不能为 nil。
func NewACPClient(provider ConnProvider, opts ClientOptions) *ACPClient {
	if provider == nil {
		panic("kiro.NewACPClient：provider 不能为 nil")
	}
	log := opts.Logger
	if log == nil {
		log = redact.DefaultLogger()
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	return &ACPClient{
		provider: provider,
		log:      log,
		permBase: "perm-" + hex.EncodeToString(b[:]) + "-",
		attached: map[*Conn]bool{},
		perms:    map[string]*pendingPermission{},
		prompts:  map[string][]*promptCall{},
	}
}

// ---- 诊断与生命周期 ----

// EnsureStarted 经 ConnProvider 启动或复用 Kiro_ACP_Process，返回它的 Initialize_Result。
func (c *ACPClient) EnsureStarted(ctx context.Context) (InitializeResult, error) {
	_, init, err := c.conn(ctx)
	return init, err
}

// Initialized 返回当前进程的 Initialize_Result；进程未启动或尚未完成 initialize 时 ok 为 false。不启动进程。
func (c *ACPClient) Initialized() (InitializeResult, bool) {
	conn, init, ok := c.provider.Current()
	if !ok || conn == nil {
		return InitializeResult{}, false
	}
	return init, true
}

// Diagnostic 返回 ConnProvider 的诊断快照。
func (c *ACPClient) Diagnostic() pluginbridge.Diagnostic { return c.provider.Diagnostic() }

// ---- 标准 ACP ----

// SessionList 不带 cwd 调用 session/list（返回所有工作目录的会话），沿 nextCursor 读完全部分页（需求 8.1）。
// 翻页期间会话的顺序可能变化，同一会话只保留第一次出现的条目；游标重复或页数超过上限时返回错误。
func (c *ACPClient) SessionList(ctx context.Context) ([]SessionSummary, error) {
	conn, init, err := c.conn(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireAdvertised(init, MethodSessionList); err != nil {
		return nil, err
	}
	var out []SessionSummary
	ids := map[string]bool{}
	cursors := map[string]bool{}
	cursor := ""
	for page := 1; ; page++ {
		var res listSessionsResponse
		if err := c.call(ctx, conn, MethodSessionList, listSessionsRequest{Cursor: cursor}, &res); err != nil {
			return nil, err
		}
		for _, s := range res.Sessions {
			if s.SessionID != "" && !ids[s.SessionID] {
				ids[s.SessionID] = true
				out = append(out, s.summary())
			}
		}
		next := res.NextCursor
		if next == "" {
			return out, nil
		}
		if cursors[next] || page >= maxListPages {
			return nil, fmt.Errorf("Kiro CLI 的会话列表分页游标重复或超过 %d 页，已停止读取", maxListPages)
		}
		cursors[next] = true
		cursor = next
	}
}

// SessionNew 以 req.Cwd 与空 mcpServers 调用 session/new。ModeID、ModelID 与 EffortLevel 都为空时不传 _meta，
// 由 Kiro CLI 采用默认值。成功后新会话由本进程持有占用，写一条 method 为 session/new 的日志。
// ctx 结束时放弃等待（见 SessionLoad 的说明）。
func (c *ACPClient) SessionNew(ctx context.Context, req NewSessionParams) (SessionConfig, error) {
	if strings.TrimSpace(req.Cwd) == "" {
		return SessionConfig{}, errors.New("新建会话需要工作目录（cwd）")
	}
	conn, init, err := c.conn(ctx)
	if err != nil {
		return SessionConfig{}, err
	}
	if err := requireAdvertised(init, MethodSessionNew); err != nil {
		return SessionConfig{}, err
	}
	params := newSessionRequest{Cwd: req.Cwd, McpServers: []json.RawMessage{}}
	if req.ModeID != "" || req.ModelID != "" || req.EffortLevel != "" {
		params.Meta = &newSessionMeta{Kiro: newSessionKiroMeta{ModeID: req.ModeID, ModelID: req.ModelID, EffortLevel: req.EffortLevel}}
	}
	var res SessionConfig
	if err := c.call(ctx, conn, MethodSessionNew, params, &res); err != nil {
		return SessionConfig{}, err
	}
	if res.SessionID == "" {
		return SessionConfig{}, errors.New("Kiro CLI 新建会话的响应缺少 sessionId")
	}
	c.log.Info(msgSessionNew, redact.String("method", MethodSessionNew), redact.String("session_id", res.SessionID))
	return res, nil
}

// SessionLoad 以 req.Cwd（session/list 记录的 cwd）、空 mcpServers 与 _meta.kiro.replayLimit 调用 session/load
// （需求 9.3、17.10）。响应不回显 sessionId，结果中的 SessionID 是所请求的 ID；_meta.replayWindow 为 nil 表示
// 整个会话已回放完。响应之前到达的回放更新都已交给 OnSessionUpdate 的回调。成功后写一条 method 为
// session/load 的日志。
//
// ctx 结束时放弃等待，之后到达的响应被丢弃，而 Kiro CLI 可能仍会打开该会话。需要得知迟到结果的调用方
// （例如加载超时后要关闭迟到打开的会话）应以不会提前结束的 ctx 在后台调用，自行计时。
func (c *ACPClient) SessionLoad(ctx context.Context, req LoadSessionParams) (LoadResult, error) {
	if req.SessionID == "" {
		return LoadResult{}, errEmptySessionID
	}
	if strings.TrimSpace(req.Cwd) == "" {
		return LoadResult{}, errors.New("加载会话需要该会话在会话列表中记录的工作目录（cwd）")
	}
	conn, init, err := c.conn(ctx)
	if err != nil {
		return LoadResult{}, err
	}
	if err := requireAdvertised(init, MethodSessionLoad); err != nil {
		return LoadResult{}, err
	}
	limit := req.ReplayLimit
	if limit <= 0 {
		limit = DefaultReplayLimit
	}
	params := loadSessionRequest{
		SessionID:  req.SessionID,
		Cwd:        req.Cwd,
		McpServers: []json.RawMessage{},
		Meta:       loadSessionMeta{Kiro: loadSessionKiroMeta{ReplayLimit: limit}},
	}
	var res loadSessionResponse
	if err := c.call(ctx, conn, MethodSessionLoad, params, &res); err != nil {
		return LoadResult{}, err
	}
	c.log.Info(msgSessionLoad, redact.String("method", MethodSessionLoad), redact.String("session_id", req.SessionID))
	return LoadResult{
		SessionConfig: SessionConfig{SessionID: req.SessionID, Modes: res.Modes, ConfigOptions: res.ConfigOptions},
		ReplayWindow:  res.Meta.ReplayWindow,
	}, nil
}

// SessionClose 在当前进程上调用 session/close，释放会话占用。进程未运行时直接返回 nil（占用已随进程退出
// 释放），不为关闭会话而启动进程。成功后写一条 method 为 session/close 的日志。
func (c *ACPClient) SessionClose(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return errEmptySessionID
	}
	conn, init, ok := c.current()
	if !ok {
		return nil
	}
	if err := requireAdvertised(init, MethodSessionClose); err != nil {
		return err
	}
	if err := c.call(ctx, conn, MethodSessionClose, sessionIDParams{SessionID: sessionID}, nil); err != nil {
		return err
	}
	c.log.Info(msgSessionClose, redact.String("method", MethodSessionClose), redact.String("session_id", sessionID))
	return nil
}

// Prompt 写出 session/prompt（params 为 sessionId 与 prompt）后立即返回句柄，不等待 Turn 结束。prompt 只能含
// text 与 image 内容块，至少一个；含图片而 Initialize_Result 没有声明图片 prompt 能力时返回 *NotAdvertisedError
// 且不发送（需求 11.6）。句柄的错误已按 acperror.go 分类。ctx 只约束写出之前的等待。
func (c *ACPClient) Prompt(ctx context.Context, sessionID string, prompt []ContentBlock) (PromptHandle, error) {
	if sessionID == "" {
		return nil, errEmptySessionID
	}
	blocks, hasImage, err := promptBlocks(prompt)
	if err != nil {
		return nil, err
	}
	conn, init, err := c.conn(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireAdvertised(init, MethodSessionPrompt); err != nil {
		return nil, err
	}
	if hasImage && !init.SupportsImagePrompt() {
		return nil, &NotAdvertisedError{Method: MethodSessionPrompt, Feature: "图片 prompt（promptCapabilities.image）"}
	}
	h := &promptCall{sessionID: sessionID, conn: conn, acked: make(chan struct{}), done: make(chan struct{})}
	// 先登记再写出：受理更新可能在 Go 返回之前就被读取 goroutine 分发。写出之前该会话不会有属于这次 prompt
	// 的受理更新（同一会话至多一个 Active_Turn，回放更新带回放标记）。
	c.addPrompt(h)
	pc, err := conn.Go(ctx, MethodSessionPrompt, promptRequest{SessionID: sessionID, Prompt: blocks})
	if err != nil {
		c.removePrompt(h)
		return nil, err
	}
	go c.finishPrompt(h, pc)
	return h, nil
}

// Cancel 发送 session/cancel 通知：发往该会话进行中的 prompt 所在的连接，没有时发往当前连接；进程未运行时
// 直接返回 nil（进程退出时其上的 Turn 已经结束）。通知没有响应，Turn 仍以 prompt 的响应结束（需求 15.3）。
func (c *ACPClient) Cancel(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return errEmptySessionID
	}
	conn := c.promptConn(sessionID)
	if conn == nil {
		cur, _, ok := c.current()
		if !ok {
			return nil
		}
		conn = cur
	}
	return conn.Notify(ctx, MethodSessionCancel, sessionIDParams{SessionID: sessionID})
}

// SetMode 调用 session/set_mode。会话必须已在当前进程中打开。
func (c *ACPClient) SetMode(ctx context.Context, sessionID, modeID string) error {
	if sessionID == "" {
		return errEmptySessionID
	}
	if modeID == "" {
		return errors.New("模式 ID 不能为空")
	}
	conn, init, err := c.conn(ctx)
	if err != nil {
		return err
	}
	if err := requireAdvertised(init, MethodSessionSetMode); err != nil {
		return err
	}
	return c.call(ctx, conn, MethodSessionSetMode, setModeRequest{SessionID: sessionID, ModeID: modeID}, nil)
}

// SetConfigOption 调用 session/set_config_option。会话必须已在当前进程中打开。
func (c *ACPClient) SetConfigOption(ctx context.Context, sessionID, configID, value string) error {
	if sessionID == "" {
		return errEmptySessionID
	}
	if configID == "" {
		return errors.New("配置项 ID 不能为空")
	}
	conn, init, err := c.conn(ctx)
	if err != nil {
		return err
	}
	if err := requireAdvertised(init, MethodSessionSetConfigOption); err != nil {
		return err
	}
	return c.call(ctx, conn, MethodSessionSetConfigOption,
		setConfigOptionRequest{SessionID: sessionID, ConfigID: configID, Value: value}, nil)
}

// RespondPermission 以 {"outcome": outcome} 回复 requestID 对应的 Approval_Request，不附带 consent 元数据
// （持久选项也一样，设计 D9）。outcome 必须是带 optionId 的 selected（optionId 必须是该请求提供的选项），
// 或不带 optionId 的 cancelled。每个请求只回复一次：已回复、不存在或其连接已关闭时返回错误且不写出。
func (c *ACPClient) RespondPermission(ctx context.Context, requestID string, outcome PermissionOutcome) error {
	switch {
	case outcome.Outcome == OutcomeSelected && outcome.OptionID != "":
	case outcome.Outcome == OutcomeCancelled && outcome.OptionID == "":
	default:
		return errors.New("审批结果无效：outcome 只能是带 optionId 的 selected，或不带 optionId 的 cancelled")
	}
	c.mu.Lock()
	p := c.perms[requestID]
	if p == nil {
		c.mu.Unlock()
		return fmt.Errorf("审批请求 %s 不存在或已经回复", requestID)
	}
	if outcome.Outcome == OutcomeSelected && !hasOption(p.options, outcome.OptionID) {
		c.mu.Unlock()
		return fmt.Errorf("%s 不是审批请求 %s 提供的选项", outcome.OptionID, requestID)
	}
	delete(c.perms, requestID)
	c.mu.Unlock()

	err := p.req.Reply(ctx, permissionReply{Outcome: outcome})
	if err != nil && !errors.Is(err, ErrAlreadyReplied) && p.conn.Err() == nil {
		// 没有写出（ctx 在拿到写锁之前结束）：恢复为待回复，允许重试。
		c.mu.Lock()
		if _, dup := c.perms[requestID]; !dup {
			c.perms[requestID] = p
		}
		c.mu.Unlock()
	}
	return err
}

// ---- 更新与审批 ----

// OnSessionUpdate 设置 session/update 的回调：每条更新按到达顺序、以 sessionId 与 update 调用一次（需求 5.7）。
// 应在首个 SessionNew 或 SessionLoad 之前设置；没有回调时更新被丢弃。回调的限制见 ACPClient 的说明。
func (c *ACPClient) OnSessionUpdate(fn func(sessionID string, update SessionUpdate)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onUpdate = fn
}

// OnPermissionRequest 设置 Approval_Request 的回调。回调收到的请求由调用方以 RespondPermission 回复一次；
// 没有回调时插件立即以 cancelled 回复，不放行任何工具调用。
func (c *ACPClient) OnPermissionRequest(fn func(req ApprovalRequest)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onPerm = fn
}

// ---- Kiro 扩展 ----

// ExtensionMethods 返回当前进程的 Extension_Method_List；尚未完成 initialize 时返回 nil。
func (c *ACPClient) ExtensionMethods() []string {
	init, ok := c.Initialized()
	if !ok {
		return nil
	}
	return init.ExtensionMethods()
}

// Steer 以 {"sessionId","message"} 调用 _session/steer（需求 10.7、16.6）。Kiro 回复 queued 为 false 时返回
// 带丢弃原因的错误。
func (c *ACPClient) Steer(ctx context.Context, sessionID, text string) error {
	if sessionID == "" {
		return errEmptySessionID
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("追加的消息不能为空")
	}
	conn, init, err := c.conn(ctx)
	if err != nil {
		return err
	}
	if err := requireAdvertised(init, MethodSessionSteer); err != nil {
		return err
	}
	var res steerResponse
	if err := c.call(ctx, conn, MethodSessionSteer, steerRequest{SessionID: sessionID, Message: text}, &res); err != nil {
		return err
	}
	if !res.Queued {
		reason := strings.TrimSpace(res.Dropped)
		if reason == "" {
			reason = "没有说明原因"
		}
		return fmt.Errorf("Kiro 没有接受追加的消息：%s", reason)
	}
	return nil
}

// RenameSession 以 {"sessionId","title"} 调用 _kiro/session/rename（不需要加载会话，会话被其他进程占用时也成功）。
// title 原样传递，由调用方去除首尾空白；去除空白后为空时返回错误且不发送。
func (c *ACPClient) RenameSession(ctx context.Context, sessionID, title string) error {
	if sessionID == "" {
		return errEmptySessionID
	}
	if strings.TrimSpace(title) == "" {
		return errors.New("会话标题不能为空")
	}
	conn, init, err := c.conn(ctx)
	if err != nil {
		return err
	}
	if err := requireAdvertised(init, MethodKiroSessionRename); err != nil {
		return err
	}
	var res successResponse
	if err := c.call(ctx, conn, MethodKiroSessionRename, renameRequest{SessionID: sessionID, Title: title}, &res); err != nil {
		return err
	}
	if res.Success != nil && !*res.Success {
		return errors.New("Kiro CLI 报告重命名会话失败")
	}
	return nil
}

// DeleteSession 删除会话（不需要加载会话）：sessionCapabilities.delete 已公布时调用标准 session/delete，
// 否则在 Extension_Method_List 含 _kiro/session/delete 时调用它；两者都没有公布时返回错误且不发送。
func (c *ACPClient) DeleteSession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return errEmptySessionID
	}
	conn, init, err := c.conn(ctx)
	if err != nil {
		return err
	}
	switch {
	case init.Advertises(MethodSessionDelete):
		return c.call(ctx, conn, MethodSessionDelete, sessionIDParams{SessionID: sessionID}, nil)
	case init.Advertises(MethodKiroSessionDelete):
		var res successResponse
		if err := c.call(ctx, conn, MethodKiroSessionDelete, sessionIDParams{SessionID: sessionID}, &res); err != nil {
			return err
		}
		if res.Success != nil && !*res.Success {
			return errors.New("Kiro CLI 报告删除会话失败")
		}
		return nil
	}
	return &NotAdvertisedError{Method: MethodSessionDelete + " 或 " + MethodKiroSessionDelete}
}

// ReadHistory 以 {"sessionId","beforeMessageId","limit"} 调用 _kiro/session/history（不需要加载会话）。
// beforeMessageID 必须非空：不带游标时 Kiro 总是返回空（需求 17.10），因此为空时返回错误且不发送。
// limit 不大于 0 时用 DefaultReplayLimit。
func (c *ACPClient) ReadHistory(ctx context.Context, sessionID, beforeMessageID string, limit int) (HistoryPage, error) {
	if sessionID == "" {
		return HistoryPage{}, errEmptySessionID
	}
	if beforeMessageID == "" {
		return HistoryPage{}, errors.New("读取历史必须提供非空的 beforeMessageId：不带游标时 Kiro 总是返回空")
	}
	if limit <= 0 {
		limit = DefaultReplayLimit
	}
	conn, init, err := c.conn(ctx)
	if err != nil {
		return HistoryPage{}, err
	}
	if err := requireAdvertised(init, MethodKiroSessionHistory); err != nil {
		return HistoryPage{}, err
	}
	var page HistoryPage
	req := historyRequest{SessionID: sessionID, BeforeMessageID: beforeMessageID, Limit: limit}
	if err := c.call(ctx, conn, MethodKiroSessionHistory, req, &page); err != nil {
		return HistoryPage{}, err
	}
	return page, nil
}

// ---- 连接与处理器 ----

// conn 经 ConnProvider 取得（必要时启动）连接，并确保已为它注册处理器。
func (c *ACPClient) conn(ctx context.Context) (*Conn, InitializeResult, error) {
	conn, init, err := c.provider.Conn(ctx)
	if err != nil {
		return nil, InitializeResult{}, err
	}
	if conn == nil {
		return nil, InitializeResult{}, errNoConn
	}
	c.attach(conn)
	return conn, init, nil
}

// current 返回当前连接（不启动进程），并确保已为它注册处理器。
func (c *ACPClient) current() (*Conn, InitializeResult, bool) {
	conn, init, ok := c.provider.Current()
	if !ok || conn == nil {
		return nil, InitializeResult{}, false
	}
	c.attach(conn)
	return conn, init, true
}

// attach 在首次使用 conn 之前注册 session/update 与 session/request_permission 的处理器（需求 4.4）。
// 注册在 c.mu 下完成，保证并发的首次调用都在注册之后才发出请求。连接关闭后清理它的待回复审批。
func (c *ACPClient) attach(conn *Conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.attached[conn] || conn.Err() != nil {
		return
	}
	c.attached[conn] = true
	conn.HandleNotification(MethodSessionUpdate, c.updateHandler(conn))
	conn.HandleRequest(MethodRequestPermission, c.permissionHandler(conn))
	go c.forget(conn)
}

func (c *ACPClient) forget(conn *Conn) {
	<-conn.Done()
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.attached, conn)
	for id, p := range c.perms {
		if p.conn == conn {
			delete(c.perms, id)
		}
	}
}

// call 发送请求并把错误分类；成功时把 result 宽松地解码到 result（为 nil 时忽略）。
func (c *ACPClient) call(ctx context.Context, conn *Conn, method string, params, result any) error {
	var raw json.RawMessage
	err := MapACPError(conn.Call(ctx, method, params, &raw))
	c.observe(method, err)
	if err != nil {
		return err
	}
	if result == nil {
		return nil
	}
	if err := decodeLenient(raw, result); err != nil {
		return fmt.Errorf("解析 Kiro CLI 对 %s 的响应失败：%w", method, err)
	}
	return nil
}

func (c *ACPClient) observe(method string, err error) {
	if o, ok := c.provider.(CallObserver); ok {
		o.ObserveCall(method, err)
	}
}

func requireAdvertised(init InitializeResult, method string) error {
	if init.Advertises(method) {
		return nil
	}
	return &NotAdvertisedError{Method: method}
}

// updateHandler 解码 session/update 并交给回调；表明受理的更新随后确认该会话最早未受理的 prompt。
func (c *ACPClient) updateHandler(conn *Conn) NotificationHandler {
	return func(n Notification) {
		var p struct {
			SessionID string        `json:"sessionId"`
			Update    SessionUpdate `json:"update"`
		}
		if err := decodeLenient(n.Params, &p); err != nil || p.SessionID == "" || p.Update.SessionUpdate == "" {
			c.log.Warn(msgBadUpdate, redact.Int("bytes", len(n.Params)))
			return
		}
		c.mu.Lock()
		fn := c.onUpdate
		c.mu.Unlock()
		if p.Update.AcknowledgesPrompt() {
			// 在回调之后确认受理；回调 panic 时（连接会恢复并继续读取）也照样确认。
			defer c.ackPrompt(conn, p.SessionID)
		}
		if fn != nil {
			fn(p.SessionID, p.Update)
		}
	}
}

// permissionHandler 解码 Approval_Request，分配 RequestID 后交给回调；没有回调时立即以 cancelled 回复。
func (c *ACPClient) permissionHandler(conn *Conn) RequestHandler {
	return func(req *InboundRequest) {
		var w wirePermissionRequest
		if err := decodeLenient(req.Params, &w); err != nil || w.SessionID == "" {
			c.log.Warn(msgBadPermission, redact.Int("bytes", len(req.Params)))
			_ = req.ReplyError(context.Background(), CodeInvalidParams, "Invalid params")
			return
		}
		c.mu.Lock()
		fn := c.onPerm
		if fn == nil {
			c.mu.Unlock()
			c.log.Warn(msgNoPermissionHandler, redact.String("session_id", w.SessionID))
			_ = req.Reply(context.Background(), permissionReply{Outcome: CancelledOutcome()})
			return
		}
		c.permSeq++
		id := c.permBase + strconv.FormatUint(c.permSeq, 10)
		c.perms[id] = &pendingPermission{req: req, conn: conn, options: slices.Clone(w.Options)}
		c.mu.Unlock()
		fn(w.approval(id))
	}
}

func hasOption(options []PermissionOption, optionID string) bool {
	for _, o := range options {
		if o.OptionID == optionID {
			return true
		}
	}
	return false
}

// ---- prompt ----

// promptBlocks 检查 prompt 的内容块并转为线上形状：text 总带 text 字段；image 必须有 mimeType 与 base64 数据。
func promptBlocks(prompt []ContentBlock) (blocks []any, hasImage bool, err error) {
	if len(prompt) == 0 {
		return nil, false, errors.New("prompt 不能为空：至少需要一个文本或图片内容块")
	}
	blocks = make([]any, 0, len(prompt))
	for i, b := range prompt {
		switch b.Type {
		case ContentTypeText:
			blocks = append(blocks, textBlockWire{Type: b.Type, Text: b.Text})
		case ContentTypeImage:
			if b.MimeType == "" || b.Data == "" {
				return nil, false, fmt.Errorf("prompt 的第 %d 个内容块是图片，但缺少 mimeType 或 base64 数据", i+1)
			}
			hasImage = true
			blocks = append(blocks, imageBlockWire{Type: b.Type, MimeType: b.MimeType, Data: b.Data, URI: b.URI})
		default:
			return nil, false, fmt.Errorf("prompt 的第 %d 个内容块类型 %q 不受支持，插件只发送 text 与 image", i+1, b.Type)
		}
	}
	return blocks, hasImage, nil
}

// finishPrompt 等待 prompt 的响应或错误，确认受理（成功响应也算），分类错误并结束句柄。
func (c *ACPClient) finishPrompt(h *promptCall, pc *PendingCall) {
	raw, err := pc.Wait(context.Background())
	var res PromptResult
	if err == nil {
		h.ack()
		c.observe(MethodSessionPrompt, nil)
		if derr := decodeLenient(raw, &res); derr != nil {
			err = fmt.Errorf("解析 Kiro CLI 对 %s 的响应失败：%w", MethodSessionPrompt, derr)
		} else if res.StopReason == "" {
			err = fmt.Errorf("Kiro CLI 对 %s 的成功响应缺少 stopReason", MethodSessionPrompt)
		}
	} else {
		err = MapACPError(err)
		c.observe(MethodSessionPrompt, err)
	}
	c.removePrompt(h)
	h.finish(res, err)
}

func (c *ACPClient) addPrompt(h *promptCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prompts[h.sessionID] = append(c.prompts[h.sessionID], h)
}

func (c *ACPClient) removePrompt(h *promptCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	list := c.prompts[h.sessionID]
	if i := slices.Index(list, h); i >= 0 {
		list = slices.Delete(list, i, i+1)
	}
	if len(list) == 0 {
		delete(c.prompts, h.sessionID)
		return
	}
	c.prompts[h.sessionID] = list
}

// ackPrompt 确认 conn 上该会话最早一个尚未受理的 prompt。
func (c *ACPClient) ackPrompt(conn *Conn, sessionID string) {
	c.mu.Lock()
	var target *promptCall
	for _, h := range c.prompts[sessionID] {
		if h.conn == conn && !h.ackSeen {
			h.ackSeen = true
			target = h
			break
		}
	}
	c.mu.Unlock()
	if target != nil {
		target.ack()
	}
}

// promptConn 返回该会话最近一个进行中的 prompt 所在的连接，没有时返回 nil。
func (c *ACPClient) promptConn(sessionID string) *Conn {
	c.mu.Lock()
	defer c.mu.Unlock()
	list := c.prompts[sessionID]
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1].conn
}

// promptCall 是 PromptHandle 的实现。
type promptCall struct {
	sessionID string
	conn      *Conn
	ackSeen   bool // 由 ACPClient.mu 保护

	acked   chan struct{}
	ackOnce sync.Once
	done    chan struct{}
	// result 与 err 在 done 关闭之前写入，之后只读。
	result PromptResult
	err    error
}

func (p *promptCall) SessionID() string      { return p.sessionID }
func (p *promptCall) Acked() <-chan struct{} { return p.acked }
func (p *promptCall) Done() <-chan struct{}  { return p.done }

func (p *promptCall) Result() (PromptResult, error) {
	select {
	case <-p.done:
		return p.result, p.err
	default:
		return PromptResult{}, errPromptPending
	}
}

func (p *promptCall) Wait(ctx context.Context) (PromptResult, error) {
	select {
	case <-p.done:
		return p.result, p.err
	case <-ctx.Done():
		select {
		case <-p.done:
			return p.result, p.err
		default:
		}
		return PromptResult{}, fmt.Errorf("等待 Kiro CLI 结束 prompt 时 context 已结束：%w", ctx.Err())
	}
}

func (p *promptCall) ack() { p.ackOnce.Do(func() { close(p.acked) }) }

func (p *promptCall) finish(res PromptResult, err error) {
	p.result, p.err = res, err
	close(p.done)
}
