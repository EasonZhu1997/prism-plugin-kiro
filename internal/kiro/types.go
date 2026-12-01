package kiro

// 本文件定义插件与 Kiro CLI（kiro-cli acp --agent-engine=v3）之间的 ACP 类型。字段以 docs/CONTRACT.md
// 与 conformance/fakeacp/testdata 中的实测夹具为准（Kiro CLI 3.7.0），只建模插件用到的字段，解码时忽略
// 未知字段（需求 5.5）。会话 ID 与消息 ID 原样传递，不假设格式（实测会话 ID 形如 sess_<uuid>）。

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// ACP 方法名。标准方法是否可以调用以 Initialize_Result 的能力声明为准，Kiro 扩展方法以
// Extension_Method_List 为准（需求 5.6，见 InitializeResult.Advertises）。
const (
	MethodInitialize             = "initialize"
	MethodSessionList            = "session/list"
	MethodSessionNew             = "session/new"
	MethodSessionLoad            = "session/load"
	MethodSessionClose           = "session/close"
	MethodSessionDelete          = "session/delete"
	MethodSessionPrompt          = "session/prompt"
	MethodSessionCancel          = "session/cancel" // 通知，没有响应
	MethodSessionSetMode         = "session/set_mode"
	MethodSessionSetConfigOption = "session/set_config_option"
	MethodSessionUpdate          = "session/update"             // Kiro CLI 发来的通知
	MethodRequestPermission      = "session/request_permission" // Kiro CLI 发来的请求（Approval_Request）
	MethodKiroSessionHistory     = "_kiro/session/history"
	MethodKiroSessionRename      = "_kiro/session/rename"
	MethodKiroSessionDelete      = "_kiro/session/delete"
	MethodSessionSteer           = "_session/steer" // 3.7.0 不公布，形状为 CONTRACT 的推测
)

// DefaultReplayLimit 是 session/load 的 _meta.kiro.replayLimit 与 _kiro/session/history 的 limit 的默认值
// （按持久化的行计数）。设计 History Reading 规定两者取同一常量；history 的上限 200 推测自源码。
const DefaultReplayLimit = 200

// session/prompt 成功响应中的 stopReason（Stop_Reason）。
const (
	StopReasonEndTurn         = "end_turn"
	StopReasonCancelled       = "cancelled"
	StopReasonRefusal         = "refusal"
	StopReasonMaxTokens       = "max_tokens"
	StopReasonMaxTurnRequests = "max_turn_requests"
)

// 内容块的类型（ContentBlock.Type）。
const (
	ContentTypeText  = "text"
	ContentTypeImage = "image"
)

// session/update 的类型（SessionUpdate.SessionUpdate）。
const (
	UpdateUserMessageChunk  = "user_message_chunk" // 只出现在回放与历史中
	UpdateAgentMessageChunk = "agent_message_chunk"
	UpdateAgentThoughtChunk = "agent_thought_chunk"
	UpdateToolCall          = "tool_call"
	UpdateToolCallUpdate    = "tool_call_update"
	UpdateAvailableCommands = "available_commands_update"
	UpdateConfigOption      = "config_option_update" // configOptions 的完整列表；模式变化也经它通知
	UpdateCurrentMode       = "current_mode_update"  // 实测没有出现
	UpdateSessionInfo       = "session_info_update"  // 种类见 _meta.kiro.kind
)

// session_info_update 的 _meta.kiro.kind（实测，见 CONTRACT 的“session/update 类型汇总”）。
const (
	InfoUserMessageIDAssigned = "user_message_id_assigned"
	InfoTurnStart             = "turn_start"
	InfoTurnEnd               = "turn_end"
	InfoTurnCompletion        = "turn_completion"
	InfoFocusUpdate           = "focus_update"
	InfoContextUsage          = "context_usage"
	InfoPendingInteraction    = "pending_interaction"
	InfoInteractionResolved   = "interaction_resolved"
	InfoSessionUsage          = "session_usage"
	InfoDisplayError          = "display_error"
)

// _meta.kiro.boundarySource 的取值：observed 是实时观察到的边界；recovered 是 session/load 为其他客户端
// 尚未结束的 Turn 合成的收尾（Synthetic_Closure，其 messageId 以 -synthetic 结尾）。
const (
	BoundaryObserved  = "observed"
	BoundaryRecovered = "recovered"
)

// 用户消息的 _meta.kiro.source（Kiro CLI 3.8.0 实测，见 CONTRACT 的“Kiro CLI 3.8.0 复核”）。Kiro 自带客户端在 Turn
// 进行中继续输入时调用 _session/steer，回放与 _kiro/session/history 中因此多出两种 source 为 steer、没有
// userMessageTag 的 user_message_chunk：引导消息本身（messageId 形如 steer-<uuid>，位于投递时的位置，即同一个 Turn
// 的中间），以及 Turn 结束后写入的边界标记（messageId 形如 steering_boundary_<uuid>，文本为空，steeringClearedIds
// 列出已清除的引导消息）。普通用户消息没有 source。
const (
	UserSourceSteer        = "steer"
	SteeringBoundaryPrefix = "steering_boundary_"
)

// 会话配置项的 id 与 category（Option_Catalog 的来源）。
const (
	ConfigIDMode        = "mode"
	ConfigIDModel       = "model"
	ConfigIDEffortLevel = "effortLevel" // 3.7.0 没有该配置项
	ConfigIDAutopilot   = "autopilot"   // on 为 Autopilot，off 为 Supervised
	ConfigCategoryMode  = "mode"
)

// Permission_Option 的 kind。
const (
	PermissionAllowOnce    = "allow_once"
	PermissionAllowAlways  = "allow_always"
	PermissionRejectOnce   = "reject_once"
	PermissionRejectAlways = "reject_always"
)

// 审批回复的 outcome（PermissionOutcome.Outcome）。
const (
	OutcomeSelected  = "selected"
	OutcomeCancelled = "cancelled"
)

// ---- initialize ----

// InitializeResult 是 initialize 的响应（Initialize_Result）。实测只有 protocolVersion、agentCapabilities 与
// authMethods 三个键，没有 agentInfo：Kiro CLI 的版本取自 `kiro-cli --version`。
type InitializeResult struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentCapabilities AgentCapabilities `json:"agentCapabilities"`
	// AuthMethods 在已登录时也有两项，不能据此判断是否需要登录。
	AuthMethods []AuthMethod `json:"authMethods,omitempty"`
}

// AgentCapabilities 是 Initialize_Result 中的 agentCapabilities。
type AgentCapabilities struct {
	LoadSession         bool                `json:"loadSession"`
	PromptCapabilities  PromptCapabilities  `json:"promptCapabilities"`
	SessionCapabilities SessionCapabilities `json:"sessionCapabilities"`
	Meta                AgentMeta           `json:"_meta"`
}

// PromptCapabilities 声明 session/prompt 可以携带的内容块类型。
type PromptCapabilities struct {
	Image           bool `json:"image"`
	Audio           bool `json:"audio,omitempty"`
	EmbeddedContext bool `json:"embeddedContext,omitempty"`
}

// SessionCapabilities 是 agentCapabilities.sessionCapabilities。实测公布 list、delete、close 与 fork，没有 resume。
type SessionCapabilities struct {
	List   Advertised `json:"list"`
	Delete Advertised `json:"delete"`
	Close  Advertised `json:"close"`
	Fork   Advertised `json:"fork"`
	Resume Advertised `json:"resume"`
}

// Advertised 表示一项以对象形式公布的能力，例如 sessionCapabilities 中的 "list": {}。键存在且值不是
// null 或 false 时为 true；实测的值都是对象，可能带 _meta。
type Advertised bool

// UnmarshalJSON 只看值是否为 null 或 false，不解析对象内容。
func (a *Advertised) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	*a = Advertised(s != "null" && s != "false")
	return nil
}

// MarshalJSON 把已公布的能力写成 {}，未公布的写成 null。
func (a Advertised) MarshalJSON() ([]byte, error) {
	if a {
		return []byte("{}"), nil
	}
	return []byte("null"), nil
}

// AgentMeta 是 agentCapabilities._meta。
type AgentMeta struct {
	Kiro KiroAgentMeta `json:"kiro"`
}

// KiroAgentMeta 是 agentCapabilities._meta.kiro 中插件用到的部分。
type KiroAgentMeta struct {
	// ExtensionMethods 是 Extension_Method_List（实测 55 个，不含 _session/steer）。
	ExtensionMethods []string `json:"extensionMethods,omitempty"`
	// ReplayMarking 为 true 时回放的更新带 _meta.kiro.replay。
	ReplayMarking bool `json:"replayMarking,omitempty"`
}

// AuthMethod 是 authMethods 中的一项。插件不调用认证方法，依赖 Kiro CLI 已保存的登录状态（需求 4.7）。
type AuthMethod struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// ExtensionMethods 返回 Extension_Method_List 的副本。
func (r InitializeResult) ExtensionMethods() []string {
	return slices.Clone(r.AgentCapabilities.Meta.Kiro.ExtensionMethods)
}

// HasExtension 报告 Extension_Method_List 是否包含 method。
func (r InitializeResult) HasExtension(method string) bool {
	return slices.Contains(r.AgentCapabilities.Meta.Kiro.ExtensionMethods, method)
}

// SupportsImagePrompt 报告 session/prompt 是否可以携带图片内容块（promptCapabilities.image）。
func (r InitializeResult) SupportsImagePrompt() bool {
	return r.AgentCapabilities.PromptCapabilities.Image
}

// Advertises 报告插件能否调用 method（需求 5.6）：session/load、session/list、session/delete 与
// session/close 看对应的能力声明；ACP v1 的基础方法（initialize、session/new、session/prompt、
// session/cancel、session/set_mode、session/set_config_option）总可调用；以下划线开头的 Kiro 扩展方法
// 必须出现在 Extension_Method_List 中；其余方法一律视为未公布。图片 prompt 另看 SupportsImagePrompt。
func (r InitializeResult) Advertises(method string) bool {
	caps := r.AgentCapabilities
	switch method {
	case MethodInitialize, MethodSessionNew, MethodSessionPrompt, MethodSessionCancel,
		MethodSessionSetMode, MethodSessionSetConfigOption:
		return true
	case MethodSessionLoad:
		return caps.LoadSession
	case MethodSessionList:
		return bool(caps.SessionCapabilities.List)
	case MethodSessionDelete:
		return bool(caps.SessionCapabilities.Delete)
	case MethodSessionClose:
		return bool(caps.SessionCapabilities.Close)
	}
	if strings.HasPrefix(method, "_") {
		return r.HasExtension(method)
	}
	return false
}

// ---- session/list ----

// SessionSummary 是 session/list 的一项。Status 只反映插件自己的 kiro-cli 进程：其他客户端正在运行的
// Turn 在这里显示为 idle。条目中没有任何会话占用信息。
type SessionSummary struct {
	SessionID string
	// Cwd 是会话的工作目录（本机绝对路径，属于隐私，外发前须脱敏）；session/load 必须原样传回。
	Cwd   string
	Title string
	// UpdatedAt 是 updatedAt；缺失或无法解析时为零值。标题与状态变化时都会更新。
	UpdatedAt time.Time
	// AgentMode、Source、Status 与 ExecutionTarget 取自 _meta.kiro：Source 为 local 或 remote；Status 实测有
	// idle、in_progress、waiting_on_user 与 failed；ExecutionTarget 为 executionTarget.kind（local 或 cloud-sandbox）。
	AgentMode       string
	Source          string
	Status          string
	ExecutionTarget string
}

// wireSessionInfo 是 session/list 条目的线上形状。
type wireSessionInfo struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
	Meta      struct {
		Kiro struct {
			AgentMode       string `json:"agentMode"`
			Source          string `json:"source"`
			Status          string `json:"status"`
			ExecutionTarget struct {
				Kind string `json:"kind"`
			} `json:"executionTarget"`
		} `json:"kiro"`
	} `json:"_meta"`
}

func (w wireSessionInfo) summary() SessionSummary {
	s := SessionSummary{
		SessionID:       w.SessionID,
		Cwd:             w.Cwd,
		Title:           w.Title,
		AgentMode:       w.Meta.Kiro.AgentMode,
		Source:          w.Meta.Kiro.Source,
		Status:          w.Meta.Kiro.Status,
		ExecutionTarget: w.Meta.Kiro.ExecutionTarget.Kind,
	}
	if t, err := time.Parse(time.RFC3339Nano, w.UpdatedAt); err == nil {
		s.UpdatedAt = t
	}
	return s
}

// ---- session/new 与 session/load ----

// NewSessionParams 是 SessionNew 的参数。
type NewSessionParams struct {
	// Cwd 是新会话的工作目录（绝对路径，由调用方校验）。
	Cwd string
	// ModeID 与 ModelID 是用户在草稿中明确选择的值，非空时才经 _meta.kiro 传入。session/new 从不传 effortLevel，
	// 草稿中选择的推理强度由调用方在会话建好之后以 session/set_config_option 应用（需求 12.5、12.18）。
	ModeID  string
	ModelID string
}

// LoadSessionParams 是 SessionLoad 的参数。
type LoadSessionParams struct {
	SessionID string
	// Cwd 必须是该会话在 session/list 中记录的 cwd（需求 9.3；不一致时 Kiro 拒绝加载）。
	Cwd string
	// ReplayLimit 是 _meta.kiro.replayLimit（行数），不大于 0 时用 DefaultReplayLimit。
	ReplayLimit int
}

// SessionConfig 是 session/new 与 session/load 响应中与 Option_Catalog 有关的部分。
type SessionConfig struct {
	// SessionID 是 session/new 返回的会话 ID；session/load 的响应不回显 sessionId，这里是所请求的 ID（需求 9.3）。
	SessionID string `json:"sessionId,omitempty"`
	// Modes 是 modes（当前模式与可用模式）；响应没有 modes 时为 nil。模式变化实测只经 mode 配置项通知，
	// 当前模式应以 category 为 mode 的配置项的 currentValue 为准。
	Modes *SessionModes `json:"modes,omitempty"`
	// ConfigOptions 是 configOptions 的完整列表：mode、model、effortLevel（可能没有）、autopilot 等。
	ConfigOptions []ConfigOption `json:"configOptions,omitempty"`
}

// SessionModes 是 modes。
type SessionModes struct {
	CurrentModeID  string        `json:"currentModeId"`
	AvailableModes []SessionMode `json:"availableModes"`
}

// SessionMode 是一个 Agent_Mode。模式来自 agent 资源，随内置与用户的 agent 变化，不能写死。
type SessionMode struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

// ConfigOption 是 configOptions 中的一个配置项（实测 type 都是 select）。
type ConfigOption struct {
	ID           string              `json:"id"`
	Name         string              `json:"name,omitempty"`
	Description  string              `json:"description,omitempty"`
	Category     string              `json:"category,omitempty"` // mode、model、thought_level，部分配置项没有
	Type         string              `json:"type,omitempty"`
	CurrentValue string              `json:"currentValue"`
	Options      []ConfigOptionValue `json:"options,omitempty"`
}

// ConfigOptionValue 是配置项的一个可选值。
type ConfigOptionValue struct {
	Value       string `json:"value"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

// LoadResult 是 session/load 的结果。
type LoadResult struct {
	SessionConfig
	// ReplayWindow 是响应的 _meta.replayWindow；为 nil 表示整个会话已回放完。
	ReplayWindow *ReplayWindow
}

// ReplayWindow 是带 replayLimit 加载、且还有更早的行时响应给出的回放窗口。OldestLoadedMessageID 可作为
// _kiro/session/history 的 beforeMessageId 向前翻页。
type ReplayWindow struct {
	HasMore               bool   `json:"hasMore"`
	RemainingOlder        int    `json:"remainingOlder,omitempty"`
	OldestLoadedMessageID string `json:"oldestLoadedMessageId,omitempty"`
}

// ---- 内容块 ----

// ContentBlock 是 ACP 的内容块：session/prompt 的 prompt 元素，以及消息片段更新的 content。
// 插件只发送 text 与 image（base64 数据，带 mimeType）。
type ContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	// Data 是 image 的 base64 数据。回放与历史中的用户图片带完整数据，外发前必须删去（需求 11.7）。
	Data string `json:"data,omitempty"`
	URI  string `json:"uri,omitempty"`
}

// TextBlock 返回 text 内容块。
func TextBlock(text string) ContentBlock { return ContentBlock{Type: ContentTypeText, Text: text} }

// ImageBlock 返回 image 内容块，data 为 base64 编码的图片数据。
func ImageBlock(mimeType, data string) ContentBlock {
	return ContentBlock{Type: ContentTypeImage, MimeType: mimeType, Data: data}
}

// ToolCallContent 是 tool_call 与 tool_call_update 的 content 元素，实测形如
// {"type":"content","content":{"type":"text","text":...}}。
type ToolCallContent struct {
	Type    string        `json:"type"`
	Content *ContentBlock `json:"content,omitempty"`
}

// ---- session/update ----

// SessionUpdate 是 session/update 通知中的 update 对象，也是 session/load 回放与 _kiro/session/history
// 的元素。未知的类型与字段一律忽略（需求 5.5）。只用于解码：content 按类型解码到 Content 或 ToolContent。
type SessionUpdate struct {
	// SessionUpdate 是更新类型，见 Update* 常量；未知类型原样保留，由上层忽略。
	SessionUpdate string `json:"sessionUpdate"`

	// Content 是消息片段（user_message_chunk、agent_message_chunk、agent_thought_chunk）的内容块。
	Content *ContentBlock `json:"-"`
	// ToolContent 是工具调用（tool_call、tool_call_update）的输出内容。
	ToolContent []ToolCallContent `json:"-"`

	// ToolCallID 关联 tool_call、tool_call_update 与 Approval_Request（需求 5.8）。
	ToolCallID string `json:"toolCallId,omitempty"`
	// Title 是工具调用的说明（tool_call 中是 agent 写的标题），或 session_info_update 顶层的会话标题。
	Title string `json:"title,omitempty"`
	// Kind 是工具种类，例如 execute。
	Kind string `json:"kind,omitempty"`
	// Status 是工具调用的状态：pending、in_progress、completed 或 failed。
	Status    string          `json:"status,omitempty"`
	RawInput  json.RawMessage `json:"rawInput,omitempty"`
	RawOutput json.RawMessage `json:"rawOutput,omitempty"`

	// ConfigOptions 是 config_option_update 携带的完整配置项列表。
	ConfigOptions []ConfigOption `json:"configOptions,omitempty"`
	// CurrentModeID 是 current_mode_update 的当前模式。
	CurrentModeID string `json:"currentModeId,omitempty"`

	Meta UpdateMeta `json:"_meta"`
}

// UpdateMeta 是 update 的 _meta。
type UpdateMeta struct {
	Kiro KiroUpdateMeta `json:"kiro"`
}

// KiroUpdateMeta 是 update 的 _meta.kiro 中插件用到的部分。
type KiroUpdateMeta struct {
	// Kind 是 session_info_update 的种类，见 Info* 常量。
	Kind string `json:"kind,omitempty"`
	// MessageID 是持久化的行 ID（回放与历史中的每条更新都有），可作为 _kiro/session/history 的游标；
	// Synthetic_Closure 的 messageId 以 -synthetic 结尾。
	MessageID string `json:"messageId,omitempty"`
	// BoundarySource 是 turn_start 与 turn_end 的来源：observed，或 Synthetic_Closure 的 recovered。
	BoundarySource string `json:"boundarySource,omitempty"`
	// Replay 为 true 表示这是 session/load 的回放（需求 13.5）。
	Replay bool `json:"replay,omitempty"`

	TurnID         string `json:"turnId,omitempty"`
	ExecutionID    string `json:"executionId,omitempty"`
	Timestamp      string `json:"timestamp,omitempty"`
	UserMessageID  string `json:"userMessageId,omitempty"` // user_message_id_assigned
	UserMessageTag string `json:"userMessageTag,omitempty"`
	StopReason     string `json:"stopReason,omitempty"` // turn_end
	// Status 是 turn_completion 的 success、aborted 或 failed，或 focus_update 中的会话状态。
	Status string `json:"status,omitempty"`
	// Title 是 focus_update 中的会话标题。
	Title          string `json:"title,omitempty"`
	ToolCallID     string `json:"toolCallId,omitempty"`     // pending_interaction 与 interaction_resolved
	Outcome        string `json:"outcome,omitempty"`        // interaction_resolved
	SelectedOption string `json:"selectedOption,omitempty"` // interaction_resolved
	FailureReason  string `json:"failureReason,omitempty"`  // 失败的 tool_call_update：cancelled、denied 或 error
	ErrorType      string `json:"errorType,omitempty"`      // display_error
	// Source 是用户消息的来源：经 _session/steer 投递的引导消息与引导边界标记为 steer（UserSourceSteer）。
	Source string `json:"source,omitempty"`
	// SteeringClearedIDs 是引导边界标记列出的、Turn 结束时已清除的引导消息 ID。
	SteeringClearedIDs []string `json:"steeringClearedIds,omitempty"`
}

// UnmarshalJSON 解码 update：content 按类型解码为内容块（消息片段）或工具输出列表（工具调用），形状不符时
// 忽略 content。字段类型与预期不符时该字段保持零值、其余字段照常解码，且不返回错误：自定义解码返回的错误会让
// encoding/json 放弃外层对象中其余的字段（例如 session/update 通知的 sessionId），因此这里宽松处理（需求 5.5）。
func (u *SessionUpdate) UnmarshalJSON(data []byte) error {
	type plain SessionUpdate // 没有 UnmarshalJSON 方法，避免递归
	var aux struct {
		plain
		RawContent json.RawMessage `json:"content"`
	}
	if err := decodeLenient(data, &aux); err != nil {
		return err
	}
	*u = SessionUpdate(aux.plain)
	if len(aux.RawContent) == 0 || string(aux.RawContent) == "null" {
		return nil
	}
	switch u.SessionUpdate {
	case UpdateUserMessageChunk, UpdateAgentMessageChunk, UpdateAgentThoughtChunk:
		var b ContentBlock
		if json.Unmarshal(aux.RawContent, &b) == nil {
			u.Content = &b
		}
	case UpdateToolCall, UpdateToolCallUpdate:
		var list []ToolCallContent
		if json.Unmarshal(aux.RawContent, &list) == nil {
			u.ToolContent = list
		}
	}
	return nil
}

// IsReplay 报告 update 是否带 _meta.kiro.replay 回放标记。
func (u SessionUpdate) IsReplay() bool { return u.Meta.Kiro.Replay }

// InfoKind 返回 session_info_update 的种类（_meta.kiro.kind）；其他类型的更新返回空串。
func (u SessionUpdate) InfoKind() string {
	if u.SessionUpdate != UpdateSessionInfo {
		return ""
	}
	return u.Meta.Kiro.Kind
}

// IsSteer 报告 update 是否是经 _session/steer 投递的用户消息：source 为 steer 的 user_message_chunk，包括引导消息本身
// 与 Turn 结束后写入的边界标记（IsSteeringBoundary）。它们不开始新的 Turn。
func (u SessionUpdate) IsSteer() bool {
	return u.SessionUpdate == UpdateUserMessageChunk && u.Meta.Kiro.Source == UserSourceSteer
}

// IsSteeringBoundary 报告 update 是否是 Turn 结束后写入的引导边界标记：source 为 steer，messageId 以
// steering_boundary_ 开头或带 steeringClearedIds。它的文本为空，不是用户输入，也不影响 Turn 的划分与结果。
func (u SessionUpdate) IsSteeringBoundary() bool {
	k := u.Meta.Kiro
	return u.IsSteer() && (strings.HasPrefix(k.MessageID, SteeringBoundaryPrefix) || len(k.SteeringClearedIDs) > 0)
}

// AcknowledgesPrompt 报告 update 是否表明 prompt 已被受理（Prompt_Acknowledgement 的更新部分）：kind 为
// user_message_id_assigned 或 turn_start 的 session_info_update，或 agent_message_chunk、agent_thought_chunk、
// tool_call、tool_call_update。带回放标记的更新、config_option_update、available_commands_update 与其他
// kind 的 session_info_update（例如 session/load 返回后尾随的 context_usage）都不算。
func (u SessionUpdate) AcknowledgesPrompt() bool {
	if u.IsReplay() {
		return false
	}
	switch u.SessionUpdate {
	case UpdateAgentMessageChunk, UpdateAgentThoughtChunk, UpdateToolCall, UpdateToolCallUpdate:
		return true
	case UpdateSessionInfo:
		k := u.Meta.Kiro.Kind
		return k == InfoUserMessageIDAssigned || k == InfoTurnStart
	}
	return false
}

// ---- 审批 ----

// ApprovalRequest 是 Kiro CLI 发来的 session/request_permission（Approval_Request）。只在会话为 Supervised
// （autopilot 为 off）时出现。插件以 RequestID 经 RespondPermission 回复，每个请求只回复一次。
type ApprovalRequest struct {
	// RequestID 是插件为该请求分配的唯一 ID（不是 JSON-RPC id，进程重启后也不重复）。
	RequestID string
	SessionID string
	// ToolCall 中的 Title 是命令文本；tool_call 更新里的 Title 是 agent 写的说明，二者按 ToolCallID 关联。
	ToolCall ApprovalToolCall
	// Options 是请求提供的 Permission_Option，审批动作只能来自这里（需求 16.2）。
	Options []PermissionOption
	// ToolID 与 Command 取自 _meta.kiro（例如 run_command 与命令文本）。
	ToolID  string
	Command string
}

// ApprovalToolCall 是审批请求中的 toolCall。
type ApprovalToolCall struct {
	ToolCallID string `json:"toolCallId"`
	Title      string `json:"title,omitempty"`
	Status     string `json:"status,omitempty"`
	Kind       string `json:"kind,omitempty"`
}

// PermissionOption 是 Approval_Request 的 options[] 中的一项（Permission_Option）。
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"` // allow_once、allow_always、reject_once 或 reject_always
}

// PermissionOutcome 是审批回复中的 outcome。回复只含 outcome，持久选项也不附带 consent 元数据（设计 D9）。
type PermissionOutcome struct {
	Outcome  string `json:"outcome"`            // selected 或 cancelled
	OptionID string `json:"optionId,omitempty"` // outcome 为 selected 时的 optionId
}

// SelectedOutcome 返回选择了 optionID 的 outcome。
func SelectedOutcome(optionID string) PermissionOutcome {
	return PermissionOutcome{Outcome: OutcomeSelected, OptionID: optionID}
}

// CancelledOutcome 返回 cancelled 的 outcome（中断、关闭与 Turn 结束时使用）。
func CancelledOutcome() PermissionOutcome { return PermissionOutcome{Outcome: OutcomeCancelled} }

// wirePermissionRequest 是 session/request_permission 参数的线上形状。
type wirePermissionRequest struct {
	SessionID string             `json:"sessionId"`
	ToolCall  ApprovalToolCall   `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
	Meta      struct {
		Kiro struct {
			ToolID  string `json:"toolId"`
			Command string `json:"command"`
		} `json:"kiro"`
	} `json:"_meta"`
}

func (w wirePermissionRequest) approval(requestID string) ApprovalRequest {
	return ApprovalRequest{
		RequestID: requestID,
		SessionID: w.SessionID,
		ToolCall:  w.ToolCall,
		Options:   slices.Clone(w.Options),
		ToolID:    w.Meta.Kiro.ToolID,
		Command:   w.Meta.Kiro.Command,
	}
}

// ---- prompt 与历史 ----

// PromptResult 是 session/prompt 的成功响应，只有 stopReason（Stop_Reason）。
type PromptResult struct {
	StopReason string `json:"stopReason"`
}

// HistoryPage 是 _kiro/session/history 的响应。Updates 是游标之前（不含游标本身）的更新，形状与回放相同
// 但不带回放标记；窗口为空时没有 OldestLoadedMessageID。
type HistoryPage struct {
	Updates               []SessionUpdate `json:"updates"`
	HasMore               bool            `json:"hasMore"`
	OldestLoadedMessageID string          `json:"oldestLoadedMessageId,omitempty"`
}

// decodeLenient 把 data 解码到 v，容忍字段类型与预期不符（*json.UnmarshalTypeError）：类型不符的字段
// 保持零值，其余字段照常解码（需求 5.5）。其他错误（例如不是 JSON 对象）照常返回。
func decodeLenient(data []byte, v any) error {
	err := json.Unmarshal(data, v)
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return nil
	}
	return err
}

// ---- 请求与响应的线上形状（docs/CONTRACT.md 各方法小节）----

// sessionIDParams 是只带 sessionId 的参数：session/close、session/cancel、session/delete 与 _kiro/session/delete。
type sessionIDParams struct {
	SessionID string `json:"sessionId"`
}

// listSessionsRequest 是 session/list 的参数：不带 cwd（返回所有工作目录的会话），第一页编码为 {}，之后只带 cursor。
type listSessionsRequest struct {
	Cursor string `json:"cursor,omitempty"`
}

type listSessionsResponse struct {
	Sessions   []wireSessionInfo `json:"sessions"`
	NextCursor string            `json:"nextCursor"`
}

// newSessionRequest 是 session/new 的参数；_meta.kiro 只带明确选择的 modeId 与 modelId，都没有时省略 _meta。
type newSessionRequest struct {
	Cwd        string            `json:"cwd"`
	McpServers []json.RawMessage `json:"mcpServers"` // 插件的 mcpServers 列表为空，编码为 []
	Meta       *newSessionMeta   `json:"_meta,omitempty"`
}

type newSessionMeta struct {
	Kiro newSessionKiroMeta `json:"kiro"`
}

type newSessionKiroMeta struct {
	ModeID  string `json:"modeId,omitempty"`
	ModelID string `json:"modelId,omitempty"`
}

// loadSessionRequest 是 session/load 的参数：session/list 记录的 cwd、空 mcpServers 与 _meta.kiro.replayLimit。
type loadSessionRequest struct {
	SessionID  string            `json:"sessionId"`
	Cwd        string            `json:"cwd"`
	McpServers []json.RawMessage `json:"mcpServers"`
	Meta       loadSessionMeta   `json:"_meta"`
}

type loadSessionMeta struct {
	Kiro loadSessionKiroMeta `json:"kiro"`
}

type loadSessionKiroMeta struct {
	ReplayLimit int `json:"replayLimit"`
}

// loadSessionResponse 是 session/load 的响应：不回显 sessionId，带 replayLimit 且有更早的行时
// _meta 中有 replayWindow。
type loadSessionResponse struct {
	Modes         *SessionModes  `json:"modes"`
	ConfigOptions []ConfigOption `json:"configOptions"`
	Meta          struct {
		ReplayWindow *ReplayWindow `json:"replayWindow"`
	} `json:"_meta"`
}

// textBlockWire 与 imageBlockWire 是 session/prompt 中 prompt 元素的线上形状：text 总带 text 字段。
type textBlockWire struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type imageBlockWire struct {
	Type     string `json:"type"`
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
	URI      string `json:"uri,omitempty"`
}

// promptRequest 是 session/prompt 的参数；内容字段名为 prompt（Kiro ACP 文档示例中的 content 与实测不符）。
type promptRequest struct {
	SessionID string `json:"sessionId"`
	Prompt    []any  `json:"prompt"`
}

type setModeRequest struct {
	SessionID string `json:"sessionId"`
	ModeID    string `json:"modeId"`
}

type setConfigOptionRequest struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

// permissionReply 是对 session/request_permission 的回复：只有 outcome（设计 D9）。
type permissionReply struct {
	Outcome PermissionOutcome `json:"outcome"`
}

// steerRequest 与 steerResponse 是 _session/steer 的形状（推测，取自 kiro-cli 自带客户端）：
// 结果为 {"queued":true}，或 {"queued":false,"dropped":"<原因>"}。
type steerRequest struct {
	SessionID string `json:"sessionId"`
	Message   string `json:"message"`
}

type steerResponse struct {
	Queued  bool   `json:"queued"`
	Dropped string `json:"dropped"`
}

// renameRequest 是 _kiro/session/rename 的参数，响应为 {"success":true}。
type renameRequest struct {
	SessionID string `json:"sessionId"`
	Title     string `json:"title"`
}

// successResponse 是 _kiro/session/rename 与 _kiro/session/delete 的响应；没有 success 时视为成功。
type successResponse struct {
	Success *bool `json:"success"`
}

// historyRequest 是 _kiro/session/history 的参数；beforeMessageId 必须非空，响应见 HistoryPage。
type historyRequest struct {
	SessionID       string `json:"sessionId"`
	BeforeMessageID string `json:"beforeMessageId"`
	Limit           int    `json:"limit"`
}
