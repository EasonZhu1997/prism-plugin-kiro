package fakeacp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 可执行入口 fake-kiro-cli 读取的环境变量。
const (
	// EnvScenario 是场景文件（JSON）的路径。
	EnvScenario = "FAKEACP_SCENARIO"
	// EnvScenarioJSON 直接给出场景 JSON 文本，优先于 EnvScenario。
	EnvScenarioJSON = "FAKEACP_SCENARIO_JSON"
	// EnvRecordDir 是记录目录：每个进程写一个 JSONL 文件，优先于场景的 recordDir。
	EnvRecordDir = "FAKEACP_RECORD_DIR"
	// EnvGateDir 是闸门目录：其中出现与闸门同名的文件即打开该闸门，优先于场景的 gateDir。
	EnvGateDir = "FAKEACP_GATE_DIR"
)

// Prompt_Acknowledgement 的发送方式（TurnSpec.Ack）。
const (
	// AckUserMessageID 先发 kind 为 user_message_id_assigned 的 session_info_update，再发 turn_start（默认，与实测一致）。
	AckUserMessageID = "user_message_id_assigned"
	// AckTurnStart 不发 user_message_id_assigned，以 turn_start 作为第一条受理信号。
	AckTurnStart = "turn_start"
	// AckNone 既不发 user_message_id_assigned 也不发 turn_start；之后的回复片段与工具调用仍按步骤发送。
	AckNone = "none"
)

// 登录状态（AuthSpec.State）。
const (
	AuthSignedIn      = "signedIn"      // 已登录（默认）
	AuthSignedOut     = "signedOut"     // 未登录：-32000，data.errorType 为 SignInRequiredError
	AuthTokenInvalid  = "tokenInvalid"  // 令牌无效：-32000，没有 data，message 以 Authentication token is invalid 开头
	AuthRefreshFailed = "refreshFailed" // 刷新失败：-32000，没有 data，message 以 Auth refresh callback failed 开头
)

// 预设错误（ErrorSpec.Preset），形状见 docs/CONTRACT.md 的“-32000 错误的区分”。
const (
	PresetUsageLimit     = "usageLimit"     // UsageLimitReachedError（已实测）
	PresetHeldElsewhere  = "heldElsewhere"  // SessionHeldElsewhereError（已实测）
	PresetSignInRequired = "signInRequired" // SignInRequiredError（推测，源码）
	PresetTokenInvalid   = "tokenInvalid"   // 没有 data 的令牌无效错误（推测，源码）
	PresetRefreshFailed  = "refreshFailed"  // 没有 data 的刷新失败错误（推测，源码）
	PresetInternal       = "internal"       // 普通的 -32603 内部错误
)

// 步骤类型（Step.Type）。
const (
	StepThought = "thought" // agent_thought_chunk
	StepMessage = "message" // agent_message_chunk
	StepTool    = "tool"    // tool_call 与 tool_call_update，Supervised 时先发 session/request_permission
	StepWait    = "wait"    // 等待 Ms 毫秒（session/cancel 会打断）
	StepGate    = "gate"    // 等待名为 Name 的闸门打开（World.OpenGate 或闸门目录中的同名文件）
	StepRaw     = "raw"     // 原样发送一条 session/update（Update 为 update 对象，可含未知类型与字段）
	StepNotify  = "notify"  // 发送任意通知（Method、Params）
	StepRequest = "request" // 发送一个入站请求（Method、Params），不等待回复，回复记入日志
	StepBadLine = "badLine" // 在 stdout 写一行无法解析的文本（Text）
	StepHuge    = "huge"    // 发送一条 text 长度为 Bytes 的 agent_message_chunk（单行超过 64 MiB 时用）
	StepExit    = "exit"    // 进程以退出码 Code 意外退出
	StepStderr  = "stderr"  // 向 stderr 写一行 Text
	// StepSteer 是 Kiro 自带客户端在 Turn 进行中经 `_session/steer` 投递的引导消息 Text（Kiro CLI 3.8.0 实测）：正文中
	// 是 source 为 steer、没有 userMessageTag 的 user_message_chunk（messageId 为 steer-<uuid>），位于投递时的位置；
	// Turn 结束后另有一条文本为空的边界标记（messageId 为 steering_boundary_<uuid>，steeringClearedIds 列出本 Turn
	// 的引导消息）。只用于预置的历史 Turn（turns 与 runningTurn，后者没有边界标记），不能用于 prompt 脚本。
	StepSteer = "steer"
)

// Scenario 是 Fake_ACP_Agent 的场景，可写成 JSON 文件，也可在 Go 测试中直接构造。所有字段都可省略，
// 零值即与 Kiro CLI 3.7.0 实测一致的默认行为（见 docs/CONTRACT.md）。
type Scenario struct {
	// Version 是 `--version` 输出 `kiro-cli <Version>` 中的版本号，默认 3.7.0。
	Version string `json:"version,omitempty"`
	// VersionOutput 完整替换 `--version` 的输出（不含换行），用于测试版本解析。
	VersionOutput string `json:"versionOutput,omitempty"`
	// RejectEngineV3 模拟不支持 V3 引擎的旧版本：收到 `--agent-engine=v3` 时向 stderr 输出参数错误，以退出码 2 退出。
	RejectEngineV3 bool `json:"rejectEngineV3,omitempty"`
	// ExitAfterMs 大于 0 时，进程启动后经过该时长意外退出，退出码为 ExitCode（默认 1）。
	ExitAfterMs int `json:"exitAfterMs,omitempty"`
	ExitCode    int `json:"exitCode,omitempty"`
	// IgnoreStdinEOF 让进程在 stdin 关闭后继续运行，只能被强制结束；用于验证孤儿防护的硬保证。
	IgnoreStdinEOF bool `json:"ignoreStdinEOF,omitempty"`
	// StdinEOFExitDelayMs 是 stdin 关闭后到退出的延迟（实测 31–48 ms），默认 0。
	StdinEOFExitDelayMs int `json:"stdinEOFExitDelayMs,omitempty"`

	Stderr     StderrSpec     `json:"stderr"`
	Initialize InitializeSpec `json:"initialize"`
	Auth       AuthSpec       `json:"auth"`

	// Quiet 关闭 `_kiro/*` 噪声通知（真实 kiro-cli 会在 new、load、set_mode 与 prompt 前后推送，插件应忽略）。
	Quiet bool `json:"quiet,omitempty"`
	// ListPageSize 大于 0 时 session/list 按该大小分页，并以 nextCursor 指向下一页。
	ListPageSize int `json:"listPageSize,omitempty"`
	// NewSessionTitle 是 session/new 创建的会话在首个 prompt 之前的标题，默认为空。
	NewSessionTitle string `json:"newSessionTitle,omitempty"`

	Catalog  CatalogSpec   `json:"catalog"`
	Sessions []SessionSpec `json:"sessions,omitempty"`
	Load     LoadSpec      `json:"load"`
	Prompt   PromptSpec    `json:"prompt"`

	// Faults 是按请求方法注入的异常，按顺序取第一条匹配且仍有剩余次数的规则。
	Faults []Fault `json:"faults,omitempty"`
	// InboundRequests 是 initialize 响应之后由 Fake 主动发给客户端的请求（例如未实现的方法，用于验证 -32601 回复）。
	InboundRequests []InboundRequest `json:"inboundRequests,omitempty"`

	// RecordDir 是可执行入口写记录的目录（环境变量 FAKEACP_RECORD_DIR 优先）。
	RecordDir string `json:"recordDir,omitempty"`
	// GateDir 是可执行入口的闸门目录（环境变量 FAKEACP_GATE_DIR 优先）。
	GateDir string `json:"gateDir,omitempty"`
}

// StderrSpec 控制进程写到 stderr 的诊断文本。
type StderrSpec struct {
	// ElevatedWarning 在启动时输出以管理员身份运行时的两行提权警告（与实测逐字一致）。
	ElevatedWarning bool `json:"elevatedWarning,omitempty"`
	// Lines 是启动时另外输出的行。
	Lines []string `json:"lines,omitempty"`
}

// InitializeSpec 控制 initialize 的响应与公布的能力。布尔指针为 nil 时取默认值 true。
type InitializeSpec struct {
	// NoResponse 让 initialize 永远不返回（用于验证 30 秒初始化超时）。
	NoResponse bool `json:"noResponse,omitempty"`
	// DelayMs 是返回 Initialize_Result 之前的延迟。
	DelayMs int `json:"delayMs,omitempty"`
	// Error 让 initialize 返回 JSON-RPC 错误。
	Error *ErrorSpec `json:"error,omitempty"`

	LoadSession *bool `json:"loadSession,omitempty"` // agentCapabilities.loadSession
	Image       *bool `json:"image,omitempty"`       // promptCapabilities.image
	List        *bool `json:"list,omitempty"`        // sessionCapabilities.list
	Delete      *bool `json:"delete,omitempty"`      // sessionCapabilities.delete
	Close       *bool `json:"close,omitempty"`       // sessionCapabilities.close
	Fork        *bool `json:"fork,omitempty"`        // sessionCapabilities.fork（Fake 不实现 session/fork）

	// ExtensionMethods 非 nil 时完整替换 Extension_Method_List（空数组表示不公布任何扩展方法）；
	// nil 时为实测的 55 个方法（不含 _session/steer）。
	ExtensionMethods []string `json:"extensionMethods,omitempty"`
	// AddExtensionMethods 与 RemoveExtensionMethods 在上述列表上增删。
	AddExtensionMethods    []string `json:"addExtensionMethods,omitempty"`
	RemoveExtensionMethods []string `json:"removeExtensionMethods,omitempty"`
	// Steer 是 AddExtensionMethods 加入 `_session/steer` 的简写（3.7.0 不公布）。
	Steer bool `json:"steer,omitempty"`
	// NoSyncStatus 不在 initialize 之后推送 `_kiro/memory/syncStatus` 通知。
	NoSyncStatus bool `json:"noSyncStatus,omitempty"`
}

// AuthSpec 控制登录状态。未登录时 initialize 照常返回，其余请求（authenticate 除外）返回认证错误。
type AuthSpec struct {
	// State 为 signedIn（默认）、signedOut、tokenInvalid 或 refreshFailed。
	State string `json:"state,omitempty"`
	// Methods 非空时只有这些方法返回认证错误。
	Methods []string `json:"methods,omitempty"`
	// RecoverAfter 大于 0 时，返回该次数的认证错误后自动变为已登录（模拟用户在终端完成登录）。
	RecoverAfter int `json:"recoverAfter,omitempty"`
}

// CatalogSpec 是会话的模式与配置项目录。
type CatalogSpec struct {
	// Modes 为 nil 时是实测的 7 个模式（vibe、spec、quick-spec、bug-fix、plan、autonomous、semantic_reviewer）。
	Modes []ModeSpec `json:"modes,omitempty"`
	// DefaultMode 是新会话的模式，默认为 Modes 的第一项（默认目录为 vibe）。
	DefaultMode string `json:"defaultMode,omitempty"`
	// Models 为 nil 时是 3.7.0 实测的 8 个模型（hasEffort 都为 false）。
	Models []ModelSpec `json:"models,omitempty"`
	// DefaultModel 是新会话的模型，默认为 Models 的第一项（默认目录为 auto）。
	DefaultModel string `json:"defaultModel,omitempty"`
	// EffortLevel 让默认模型目录中除 auto 外的模型都支持推理强度（low、medium、high，默认 medium），
	// 当前模型支持时 configOptions 中出现 configId 为 effortLevel（category 为 thought_level）的配置项。
	EffortLevel bool `json:"effortLevel,omitempty"`
	// NoAutopilot 不公布 autopilot 配置项。
	NoAutopilot bool `json:"noAutopilot,omitempty"`
	// DefaultAutopilot 是新会话 autopilot 的值，on（默认，工具无需确认即执行）或 off（Supervised）。
	DefaultAutopilot string `json:"defaultAutopilot,omitempty"`
	// NoModeConfigOption 不公布 category 为 mode 的配置项（模式只出现在 modes 中）。
	NoModeConfigOption bool `json:"noModeConfigOption,omitempty"`
	// NoModes 让 session/new 与 session/load 的响应不含 modes 字段（模式只出现在 mode 配置项中）。
	NoModes bool `json:"noModes,omitempty"`
	// CurrentModeUpdate 让 session/set_mode 在 config_option_update 之外再推送 current_mode_update（实测不推送）。
	CurrentModeUpdate bool `json:"currentModeUpdate,omitempty"`
}

// ModeSpec 是一个 Agent_Mode。
type ModeSpec struct {
	ID             string `json:"id"`
	Name           string `json:"name,omitempty"`
	Description    string `json:"description,omitempty"`
	WelcomeMessage string `json:"welcomeMessage,omitempty"`
}

// ModelSpec 是一个模型选项。EffortLevels 非空表示该模型支持推理强度；ThinkingToggleable 为 true 时
// 选项的 `_meta.kiro` 另有 defaultThinkingEnabled（取 DefaultThinkingEnabled）。
type ModelSpec struct {
	Value                  string   `json:"value"`
	Name                   string   `json:"name,omitempty"`
	Description            string   `json:"description,omitempty"`
	EffortLevels           []string `json:"effortLevels,omitempty"`
	DefaultEffortLevel     string   `json:"defaultEffortLevel,omitempty"`
	ThinkingToggleable     bool     `json:"thinkingToggleable,omitempty"`
	DefaultThinkingEnabled bool     `json:"defaultThinkingEnabled,omitempty"`
}

// SessionSpec 是场景预置的一个会话。
type SessionSpec struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Title     string `json:"title,omitempty"`
	// CreatedAt 与 UpdatedAt 为 RFC 3339 时间，省略时按会话顺序生成固定时间。
	CreatedAt string `json:"createdAt,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
	// Source 为 local（默认）或 remote。
	Source string `json:"source,omitempty"`
	// Status 是 session/list 的 `_meta.kiro.status`，默认 idle，可为任意值（包括未知值）。
	// 本实例在该会话上运行 Turn 后改为显示本实例观察到的状态（status 只反映本进程）。
	Status string `json:"status,omitempty"`

	Mode        string `json:"mode,omitempty"`
	Model       string `json:"model,omitempty"`
	EffortLevel string `json:"effortLevel,omitempty"`
	Autopilot   string `json:"autopilot,omitempty"`

	// HeldBy 表示会话的占用已被其他客户端持有：加载照常成功，但 prompt 以 SessionHeldElsewhereError 拒绝。
	HeldBy *HolderSpec `json:"heldBy,omitempty"`
	// Turns 是已完成的历史 Turn，用于回放与 `_kiro/session/history`。
	Turns []TurnSpec `json:"turns,omitempty"`
	// RunningTurn 是其他客户端正在进行、尚未结束的 Turn：加载时回放末尾带合成收尾（Synthetic_Closure）。
	RunningTurn *TurnSpec `json:"runningTurn,omitempty"`
}

// HolderSpec 是占用会话的其他客户端。
type HolderSpec struct {
	// Name 是持有方的 clientInfo 名称，出现在 SessionHeldElsewhereError 的 message 中，默认 Kiro IDE。
	Name string `json:"name,omitempty"`
	// PID 是持有方的进程号，默认 4242。
	PID int `json:"pid,omitempty"`
}

// TurnSpec 描述一个 Turn：既用于预置会话的历史 Turn，也用作 session/prompt 的脚本。
type TurnSpec struct {
	// User 是历史 Turn 的用户消息；用作 prompt 脚本时忽略（以实际收到的 prompt 为准）。
	User *UserSpec `json:"user,omitempty"`
	// Steps 是助手一侧依次发生的步骤。
	Steps []Step `json:"steps,omitempty"`
	// StopReason 是 prompt 成功响应的 stopReason，默认 end_turn；可为 cancelled、refusal、max_tokens、max_turn_requests。
	StopReason string `json:"stopReason,omitempty"`
	// Error 让 prompt 以 JSON-RPC 错误结束（默认在受理之后，与实测的额度错误一致）。
	Error *ErrorSpec `json:"error,omitempty"`

	// 以下字段只在用作 prompt 脚本时生效。

	// Ack 是受理信号的发送方式：user_message_id_assigned（默认）、turn_start 或 none。
	Ack string `json:"ack,omitempty"`
	// AckDelayMs 是写出 prompt 之后到发送受理信号的延迟。
	AckDelayMs int `json:"ackDelayMs,omitempty"`
	// NoLeadingConfigUpdate 不在受理之前推送 config_option_update（实测多数 prompt 的第一条更新是它）。
	NoLeadingConfigUpdate bool `json:"noLeadingConfigUpdate,omitempty"`
	// ErrorBeforeAck 让 Error 在任何更新之前返回（与实测的会话占用错误一致）。
	ErrorBeforeAck bool `json:"errorBeforeAck,omitempty"`
	// ErrorDelayMs 是 ErrorBeforeAck 时返回错误之前的延迟。
	ErrorDelayMs int `json:"errorDelayMs,omitempty"`
	// ResponseDelayMs 是 turn_end 与 prompt 响应之间的延迟（实测 1–20 ms）。
	ResponseDelayMs int `json:"responseDelayMs,omitempty"`
	// CancelDelayMs 是收到 session/cancel 之后到返回 cancelled 的延迟（实测约 21 ms）。
	CancelDelayMs int `json:"cancelDelayMs,omitempty"`
	// Hang 让 Turn 在步骤结束后不返回，直到 session/cancel。
	Hang bool `json:"hang,omitempty"`
}

// UserSpec 是历史 Turn 的用户消息。
type UserSpec struct {
	Text   string      `json:"text,omitempty"`
	Images []ImageSpec `json:"images,omitempty"`
}

// ImageSpec 是用户消息中的图片。Data 为 base64，省略时使用内置的 1x1 PNG。
type ImageSpec struct {
	MimeType string `json:"mimeType,omitempty"`
	Data     string `json:"data,omitempty"`
}

// Step 是 Turn 中助手一侧的一个步骤，字段按 Type 取用。
type Step struct {
	Type string `json:"type"`
	// DelayMs 是该步骤开始之前的延迟；ChunkDelayMs 是相邻片段之间的延迟。
	DelayMs      int `json:"delayMs,omitempty"`
	ChunkDelayMs int `json:"chunkDelayMs,omitempty"`

	// thought、message、badLine、stderr、steer：文本；Chunks 为拆成的片段数（默认 1，steer 不拆分）。
	Text   string `json:"text,omitempty"`
	Chunks int    `json:"chunks,omitempty"`
	// steer：WindowEdge 为 true 时，回放与 `_kiro/session/history` 的窗口起点可以停在这条引导消息上。实测 3.8.0 的窗口
	// 只对齐到普通用户消息（limit 为 2 时仍从该 Turn 的用户消息开始），这里用来验证分页从引导消息处切开时客户端的处理。
	WindowEdge bool `json:"windowEdge,omitempty"`

	// tool：Title 是 tool_call 的说明（agent 写的标题），Command 是命令文本（审批请求的 toolCall.title），
	// Kind 默认 execute，Output 是工具输出，Fail 让工具以 failed 结束。
	Title   string `json:"title,omitempty"`
	Command string `json:"command,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Output  string `json:"output,omitempty"`
	Fail    bool   `json:"fail,omitempty"`
	// Approval 为 nil 时按会话的 autopilot 决定是否审批（off 时审批）；true 或 false 强制。
	Approval *bool `json:"approval,omitempty"`
	// Options 替换默认的四个 Permission_Option（accept、always-accept、reject、always-reject）。
	Options []PermissionOption `json:"options,omitempty"`
	// AskType 与 Scopes 是 `_meta.kiro.consent` 的 askType（默认 implicit）与 scopes（默认 session、workspace、user）。
	AskType string   `json:"askType,omitempty"`
	Scopes  []string `json:"scopes,omitempty"`

	// wait：毫秒数。gate：闸门名。
	Ms   int    `json:"ms,omitempty"`
	Name string `json:"name,omitempty"`

	// raw：update 对象。notify、request：方法与参数。
	Update json.RawMessage `json:"update,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`

	// huge：text 的字节数。
	Bytes int `json:"bytes,omitempty"`
	// exit：退出码。
	Code int `json:"code,omitempty"`
}

// PermissionOption 是 session/request_permission 的一个选项。
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// ErrorSpec 是注入的 JSON-RPC 错误：Preset 非空时使用预设形状，否则使用 Code、Message 与 Data。
type ErrorSpec struct {
	Preset  string          `json:"preset,omitempty"`
	Code    int             `json:"code,omitempty"`
	Message string          `json:"message,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	// Holder 与 PID 用于 heldElsewhere 预设的持有方名称与进程号（默认 Kiro IDE 与 4242）。
	Holder string `json:"holder,omitempty"`
	PID    int    `json:"pid,omitempty"`
}

// LoadSpec 控制 session/load。
type LoadSpec struct {
	// DelayMs 是回放开始之前的延迟。
	DelayMs int `json:"delayMs,omitempty"`
	// TrailingDelayMs 是响应之后到推送尾随状态更新（context_usage 与 available_commands_update）的延迟。
	TrailingDelayMs int `json:"trailingDelayMs,omitempty"`
	// TrailingRepeat 是尾随状态更新的组数，默认 1；NoTrailing 关闭尾随更新。
	TrailingRepeat int  `json:"trailingRepeat,omitempty"`
	NoTrailing     bool `json:"noTrailing,omitempty"`
	// TrailingConfigUpdate 让每组尾随更新另含一条 config_option_update（插件不得把它算作 prompt 的受理）。
	TrailingConfigUpdate bool `json:"trailingConfigUpdate,omitempty"`
	// ReplayAfterResponse 把回放的最后 N 条更新推迟到响应之后发送（仍带 `_meta.kiro.replay`），模拟在途的回放更新。
	ReplayAfterResponse int `json:"replayAfterResponse,omitempty"`
}

// PromptSpec 选择 session/prompt 的脚本：先按 Rules，再按 Queue（所有会话共用，依次取用），最后用 Default。
type PromptSpec struct {
	Default *TurnSpec    `json:"default,omitempty"`
	Queue   []TurnSpec   `json:"queue,omitempty"`
	Rules   []PromptRule `json:"rules,omitempty"`
}

// PromptRule 按 prompt 文本或会话选择脚本。
type PromptRule struct {
	// TextContains 非空时只匹配文本包含它的 prompt；SessionID 非空时只匹配该会话。
	TextContains string `json:"textContains,omitempty"`
	SessionID    string `json:"sessionId,omitempty"`
	// Times 大于 0 时规则只生效该次数。
	Times int      `json:"times,omitempty"`
	Turn  TurnSpec `json:"turn"`
}

// Fault 是按请求方法注入的异常。动作按 RawLinesBefore、DelayMs、Exit、NoResponse、Error 的顺序执行；
// 没有 Exit、NoResponse 与 Error 时，延迟之后照常处理请求（PadBytes 作用于该响应）。
type Fault struct {
	// Method 是匹配的方法（请求或通知），"*" 匹配全部。
	Method string `json:"method"`
	// SessionID 非空时只匹配 params.sessionId 等于它的调用。
	SessionID string `json:"sessionId,omitempty"`
	// Match 是 params 的浅匹配：每个键的值都必须与 params 中同名字段的 JSON 值相等。
	Match map[string]json.RawMessage `json:"match,omitempty"`
	// Skip 跳过前 N 次匹配；Times 大于 0 时只生效该次数。
	Skip  int `json:"skip,omitempty"`
	Times int `json:"times,omitempty"`

	RawLinesBefore []string   `json:"rawLinesBefore,omitempty"`
	DelayMs        int        `json:"delayMs,omitempty"`
	Exit           *int       `json:"exit,omitempty"`
	NoResponse     bool       `json:"noResponse,omitempty"`
	Error          *ErrorSpec `json:"error,omitempty"`
	// PadBytes 大于 0 时在响应 result 中加入填充字段 fakePadding，使该行至少达到这么多字节。
	PadBytes int `json:"padBytes,omitempty"`
}

// InboundRequest 是 Fake 主动发给客户端的请求，在 initialize 响应之后经过 DelayMs 发送。
type InboundRequest struct {
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
	DelayMs int             `json:"delayMs,omitempty"`
}

// ParseScenario 解析场景 JSON（拒绝未知字段）并检查取值。空输入得到默认场景。
func ParseScenario(data []byte) (*Scenario, error) {
	sc := &Scenario{}
	if len(bytes.TrimSpace(data)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(sc); err != nil {
			return nil, fmt.Errorf("解析场景 JSON 失败：%w", err)
		}
	}
	if err := sc.Validate(); err != nil {
		return nil, err
	}
	return sc, nil
}

// LoadScenario 读取并解析场景文件。
func LoadScenario(path string) (*Scenario, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取场景文件失败：%w", err)
	}
	return ParseScenario(data)
}

// JSON 返回场景的 JSON 编码。
func (sc *Scenario) JSON() []byte {
	data, err := json.MarshalIndent(sc, "", "  ")
	if err != nil {
		// Scenario 只含可编码的字段，这里不会失败。
		panic(err)
	}
	return data
}

// WriteFile 把场景写到 path，供可执行入口经 FAKEACP_SCENARIO 读取。
func (sc *Scenario) WriteFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, sc.JSON(), 0o644)
}

// Validate 检查场景取值是否自洽。
func (sc *Scenario) Validate() error {
	var errs []error
	cat := sc.catalog()
	modeSet := map[string]bool{}
	for _, m := range cat.Modes {
		if m.ID == "" {
			errs = append(errs, errors.New("catalog.modes 中有空的 id"))
		}
		if modeSet[m.ID] {
			errs = append(errs, fmt.Errorf("catalog.modes 中 %q 重复", m.ID))
		}
		modeSet[m.ID] = true
	}
	if len(cat.Modes) == 0 {
		errs = append(errs, errors.New("catalog.modes 不能为空数组"))
	}
	modelSet := map[string]ModelSpec{}
	for _, m := range cat.Models {
		if m.Value == "" {
			errs = append(errs, errors.New("catalog.models 中有空的 value"))
		}
		if _, dup := modelSet[m.Value]; dup {
			errs = append(errs, fmt.Errorf("catalog.models 中 %q 重复", m.Value))
		}
		modelSet[m.Value] = m
		if m.DefaultEffortLevel != "" && !contains(m.EffortLevels, m.DefaultEffortLevel) {
			errs = append(errs, fmt.Errorf("模型 %q 的 defaultEffortLevel 不在 effortLevels 中", m.Value))
		}
	}
	if len(cat.Models) == 0 {
		errs = append(errs, errors.New("catalog.models 不能为空数组"))
	}
	if cat.DefaultMode != "" && !modeSet[cat.DefaultMode] {
		errs = append(errs, fmt.Errorf("catalog.defaultMode %q 不在模式目录中", cat.DefaultMode))
	}
	if cat.DefaultModel != "" {
		if _, ok := modelSet[cat.DefaultModel]; !ok {
			errs = append(errs, fmt.Errorf("catalog.defaultModel %q 不在模型目录中", cat.DefaultModel))
		}
	}
	if v := cat.DefaultAutopilot; v != "" && v != "on" && v != "off" {
		errs = append(errs, fmt.Errorf("catalog.defaultAutopilot 只能是 on 或 off，实际为 %q", v))
	}
	switch sc.Auth.State {
	case "", AuthSignedIn, AuthSignedOut, AuthTokenInvalid, AuthRefreshFailed:
	default:
		errs = append(errs, fmt.Errorf("auth.state 取值无效：%q", sc.Auth.State))
	}
	ids := map[string]bool{}
	for i, s := range sc.Sessions {
		where := fmt.Sprintf("sessions[%d]", i)
		if s.SessionID == "" {
			errs = append(errs, fmt.Errorf("%s 缺少 sessionId", where))
		}
		if ids[s.SessionID] {
			errs = append(errs, fmt.Errorf("%s 的 sessionId %q 重复", where, s.SessionID))
		}
		ids[s.SessionID] = true
		if strings.TrimSpace(s.Cwd) == "" {
			errs = append(errs, fmt.Errorf("%s 缺少 cwd", where))
		}
		if s.Source != "" && s.Source != "local" && s.Source != "remote" {
			errs = append(errs, fmt.Errorf("%s 的 source 只能是 local 或 remote", where))
		}
		if s.Mode != "" && !modeSet[s.Mode] {
			errs = append(errs, fmt.Errorf("%s 的 mode %q 不在模式目录中", where, s.Mode))
		}
		if s.Model != "" {
			if _, ok := modelSet[s.Model]; !ok {
				errs = append(errs, fmt.Errorf("%s 的 model %q 不在模型目录中", where, s.Model))
			}
		}
		if s.EffortLevel != "" {
			if m := modelSet[nonEmpty(s.Model, cat.DefaultModel)]; !contains(m.EffortLevels, s.EffortLevel) {
				errs = append(errs, fmt.Errorf("%s 的 effortLevel %q 不被模型 %q 支持", where, s.EffortLevel, m.Value))
			}
		}
		if s.Autopilot != "" && s.Autopilot != "on" && s.Autopilot != "off" {
			errs = append(errs, fmt.Errorf("%s 的 autopilot 只能是 on 或 off", where))
		}
		for _, ts := range []string{s.CreatedAt, s.UpdatedAt} {
			if ts != "" {
				if _, err := parseTime(ts); err != nil {
					errs = append(errs, fmt.Errorf("%s 的时间 %q 不是 RFC 3339 格式", where, ts))
				}
			}
		}
		for j, t := range s.Turns {
			errs = append(errs, validateTurn(fmt.Sprintf("%s.turns[%d]", where, j), t)...)
		}
		if s.RunningTurn != nil {
			errs = append(errs, validateTurn(where+".runningTurn", *s.RunningTurn)...)
		}
	}
	if sc.Prompt.Default != nil {
		errs = append(errs, validatePromptTurn("prompt.default", *sc.Prompt.Default)...)
	}
	for i, t := range sc.Prompt.Queue {
		errs = append(errs, validatePromptTurn(fmt.Sprintf("prompt.queue[%d]", i), t)...)
	}
	for i, r := range sc.Prompt.Rules {
		errs = append(errs, validatePromptTurn(fmt.Sprintf("prompt.rules[%d].turn", i), r.Turn)...)
	}
	for i, f := range sc.Faults {
		if f.Method == "" {
			errs = append(errs, fmt.Errorf("faults[%d] 缺少 method", i))
		}
		if f.Error != nil {
			if err := validateError(f.Error); err != nil {
				errs = append(errs, fmt.Errorf("faults[%d].error：%w", i, err))
			}
		}
	}
	if sc.Initialize.Error != nil {
		if err := validateError(sc.Initialize.Error); err != nil {
			errs = append(errs, fmt.Errorf("initialize.error：%w", err))
		}
	}
	for i, r := range sc.InboundRequests {
		if r.Method == "" {
			errs = append(errs, fmt.Errorf("inboundRequests[%d] 缺少 method", i))
		}
	}
	return errors.Join(errs...)
}

func validateTurn(where string, t TurnSpec) []error {
	var errs []error
	switch t.StopReason {
	case "", "end_turn", "cancelled", "refusal", "max_tokens", "max_turn_requests":
	default:
		errs = append(errs, fmt.Errorf("%s 的 stopReason 取值无效：%q", where, t.StopReason))
	}
	switch t.Ack {
	case "", AckUserMessageID, AckTurnStart, AckNone:
	default:
		errs = append(errs, fmt.Errorf("%s 的 ack 取值无效：%q", where, t.Ack))
	}
	if t.Error != nil {
		if err := validateError(t.Error); err != nil {
			errs = append(errs, fmt.Errorf("%s.error：%w", where, err))
		}
	}
	for i, st := range t.Steps {
		switch st.Type {
		case StepThought, StepMessage, StepTool, StepWait, StepGate, StepRaw, StepNotify, StepRequest,
			StepBadLine, StepHuge, StepExit, StepStderr, StepSteer:
		default:
			errs = append(errs, fmt.Errorf("%s.steps[%d] 的 type 取值无效：%q", where, i, st.Type))
		}
		if st.Type == StepGate && st.Name == "" {
			errs = append(errs, fmt.Errorf("%s.steps[%d] 的 gate 缺少 name", where, i))
		}
		if (st.Type == StepNotify || st.Type == StepRequest) && st.Method == "" {
			errs = append(errs, fmt.Errorf("%s.steps[%d] 缺少 method", where, i))
		}
		if st.Type == StepRaw && len(st.Update) == 0 {
			errs = append(errs, fmt.Errorf("%s.steps[%d] 的 raw 缺少 update", where, i))
		}
	}
	return errs
}

// validatePromptTurn 检查 prompt 脚本：在 validateTurn 之外，steer 步骤只能用于会话预置的历史 Turn。
func validatePromptTurn(where string, t TurnSpec) []error {
	errs := validateTurn(where, t)
	for i, st := range t.Steps {
		if st.Type == StepSteer {
			errs = append(errs, fmt.Errorf("%s.steps[%d] 的 steer 只能用于会话预置的 turns 与 runningTurn", where, i))
		}
	}
	return errs
}

func validateError(e *ErrorSpec) error {
	switch e.Preset {
	case "":
		if e.Code == 0 || e.Message == "" {
			return errors.New("没有 preset 时必须给出 code 与 message")
		}
	case PresetUsageLimit, PresetHeldElsewhere, PresetSignInRequired, PresetTokenInvalid, PresetRefreshFailed, PresetInternal:
	default:
		return fmt.Errorf("preset 取值无效：%q", e.Preset)
	}
	return nil
}

// boolOr 返回 *p，p 为 nil 时返回 def。
func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// Bool 返回指向 v 的指针，便于在 Go 中构造场景。
func Bool(v bool) *bool { return &v }

// Int 返回指向 v 的指针，便于构造 Fault.Exit。
func Int(v int) *int { return &v }

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
