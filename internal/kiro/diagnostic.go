package kiro

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// 诊断映射（设计 Diagnostics Mapping，需求 7）：把 Kiro ACP 进程的运行状态映射为 SDK 的 Diagnostic，
// 字段取值遵循 Hub 0.1.24 的统一诊断协议（Hub internal/diagnostics 的状态、动作与 facts）。
//
// Hub 0.1.24 的 Panel 只看 Capability 的 Available 与 UnavailableReason，不看 Diagnostics，因此每个
// 非 ready 状态的 summary 都写成能单独说明问题与处理方法的一句话，UnavailableReason 与它相同（需求 7.9）；
// detail 补充原因与完整的处理步骤。

// DiagnosticComponent 是 Agent_Diagnostic 的 component（需求 7.6）。
const DiagnosticComponent = "Kiro CLI"

// DiagnosticTransport 是 facts.transport 的取值：插件经 stdio 上的 ACP 与 kiro-cli 通信。
const DiagnosticTransport = "acp"

// KiroCLIInstallDocsURL 是 Kiro CLI 官方安装文档的地址，写进 program_not_found 的 detail（需求 3.4）。
// 原来的 https://kiro.dev/docs/cli/installation/ 已重定向到这里。
const KiroCLIInstallDocsURL = "https://kiro.dev/docs/getting-started/installation/"

// Agent_Diagnostic 的 state 取值（Hub internal/diagnostics 的 State）。
const (
	DiagStateConnecting         = "connecting"
	DiagStateNotInstalled       = "not_installed"
	DiagStateNeedsConfiguration = "needs_configuration"
	DiagStateIncompatible       = "incompatible"
	DiagStateUnavailable        = "unavailable"
	DiagStateReady              = "ready"
)

// Agent_Diagnostic 的 code 取值（设计 Diagnostics Mapping）。location_invalid 与 program_not_found
// 与 LocateCode 的取值相同。
const (
	DiagCodeRuntimeConnecting  = "runtime_connecting"
	DiagCodeLocationInvalid    = string(LocateLocationInvalid)
	DiagCodeProgramNotFound    = string(LocateProgramNotFound)
	DiagCodeAuthRequired       = "authentication_required"
	DiagCodeCapabilityMissing  = "capability_missing"
	DiagCodeEngineUnsupported  = "engine_unsupported"
	DiagCodeRuntimeUnavailable = "runtime_unavailable"
	DiagCodeReady              = "ready"
)

// Agent_Diagnostic 的 actions 取值（Hub 定义的修复动作）。
const (
	DiagActionRecheck      = "recheck"       // 重新检查，Hub 随后再次调用 adapter.probe
	DiagActionOpenDownload = "open_download" // 打开下载或安装页面
	DiagActionLocateAgent  = "locate_agent"  // 重新指定程序位置
)

const (
	// diagInitTimeoutText 是需求 4.5 的初始化期限，写进说明。
	diagInitTimeoutText = "30 秒"
	// diagMaxStartFailures 是需求 4.10 的连续启动失败上限，写进说明。
	diagMaxStartFailures = 5
	// diagFragmentRunes 是嵌入 detail 的动态说明（定位错误、启动失败原因、session/list 错误）的字符上限。
	diagFragmentRunes = 300
)

// ProcessPhase 是当前 Kiro ACP 进程的运行阶段，由 Supervisor 填写。
type ProcessPhase string

const (
	// ProcessIdle 表示没有运行中的进程：尚未启动，或上一个进程已退出、等待下一次需要 Kiro CLI 的请求
	// （adapter.probe 也算）再启动。零值等同 ProcessIdle。
	ProcessIdle ProcessPhase = "idle"
	// ProcessStarting 表示已启动 kiro-cli acp --agent-engine=v3，正在等待 Initialize_Result（需求 7.2）。
	ProcessStarting ProcessPhase = "starting"
	// ProcessInitialized 表示进程在运行，且已返回 Initialize_Result。
	ProcessInitialized ProcessPhase = "initialized"
)

// StartFailure 是最近一次启动失败的原因，由 Supervisor 填写。
type StartFailure string

const (
	// StartFailureNone 表示最近一次启动没有失败。
	StartFailureNone StartFailure = ""
	// StartFailureEngineRejected 表示 kiro-cli 拒绝了 --agent-engine=v3 参数（版本过旧，需求 7.5）。
	StartFailureEngineRejected StartFailure = "engine_rejected"
	// StartFailureInitTimeout 表示启动后 30 秒内没有返回 Initialize_Result，进程已被终止（需求 4.5）。
	StartFailureInitTimeout StartFailure = "init_timeout"
	// StartFailureExited 表示无法启动进程、initialize 返回错误，或进程在返回 Initialize_Result 之前退出。
	StartFailureExited StartFailure = "exited"
)

// RequiredCapabilities 记录 Initialize_Result 是否声明了插件必需的能力（需求 7.4）。
type RequiredCapabilities struct {
	// LoadSession 对应 agentCapabilities.loadSession：继续已有会话要先 session/load。
	LoadSession bool
	// SessionList 对应 agentCapabilities.sessionCapabilities.list：列出会话。
	SessionList bool
	// SessionClose 对应 agentCapabilities.sessionCapabilities.close：没有它，插件只能靠进程退出释放
	// 会话占用，无法做到空闲时不占用会话（D2）。
	SessionClose bool
}

// missing 返回缺少的能力的中文名称，顺序固定。
func (c RequiredCapabilities) missing() []string {
	var out []string
	if !c.LoadSession {
		out = append(out, "加载会话（loadSession）")
	}
	if !c.SessionList {
		out = append(out, "会话列表（sessionCapabilities.list）")
	}
	if !c.SessionClose {
		out = append(out, "会话关闭（sessionCapabilities.close）")
	}
	return out
}

// RequestErrorKind 是一次失败的请求按 -32000 错误分类（设计 Error Handling，由 ACP 客户端识别）得到的
// 类别中与诊断有关的部分，由上层按实际的错误类型填写。零值等同 RequestErrorOther。
type RequestErrorKind string

const (
	// RequestErrorOther 是其余错误（包括会话占用 SessionHeldElsewhereError）：诊断不变。
	RequestErrorOther RequestErrorKind = "other"
	// RequestErrorAuth 是需要认证的错误：data.errorType 为 SignInRequiredError，或没有 data 且 message
	// 表明访问令牌无效、刷新失败。诊断转为 needs_configuration（需求 4.6）。
	RequestErrorAuth RequestErrorKind = "auth"
	// RequestErrorUsageLimit 是额度用尽（UsageLimitReachedError）：只影响该 Turn，诊断的 state 与
	// Capability 的 Available 保持原值（需求 7.13，D6）。
	RequestErrorUsageLimit RequestErrorKind = "usage_limit"
)

// DiagnosticInput 是诊断映射的输入：Supervisor 按实际运行情况填写的状态快照。零值表示尚未启动、
// 已找到 kiro-cli（LocateErr 为 nil），映射为 connecting。
//
// Diagnose 按以下优先级取第一个成立的情形（设计 Diagnostics Mapping）：
//
//  1. Phase 为 ProcessInitialized：缺少必需能力→incompatible/capability_missing；需要认证→
//     needs_configuration/authentication_required；最近一次 session/list 成功→ready；最近一次
//     session/list 失败→unavailable/runtime_unavailable；还没有 session/list 的结果→connecting。
//     进程在运行时以它为准，不看 LocateErr。
//  2. LocateErr 不为 nil：not_installed/location_invalid 或 not_installed/program_not_found。
//  3. Phase 为 ProcessStarting：connecting/runtime_connecting。
//  4. 进程不在运行：拒绝 --agent-engine=v3→incompatible/engine_unsupported；已停止自动重启（连续 5 次
//     启动失败）或 30 秒未初始化→unavailable/runtime_unavailable；其余（尚未启动、等待重启）→connecting。
type DiagnosticInput struct {
	// LocateErr 是最近一次 Locator.Locate 的错误（*LocateError）；nil 表示已找到 kiro-cli。
	// 其他类型的错误按 program_not_found 处理。
	LocateErr error
	// Version 是 kiro-cli --version 报告的版本号（VersionChecker 的结果），未知时为空；
	// 不是版本号形状的值被忽略。
	Version string

	// Phase 是当前 Kiro ACP 进程的运行阶段。
	Phase ProcessPhase
	// Capabilities 是当前进程的 Initialize_Result 声明的必需能力，只在 Phase 为 ProcessInitialized 时使用。
	// 缺少能力时 Supervisor 应保持 Phase 为 ProcessInitialized，诊断据此报告 incompatible。
	Capabilities RequiredCapabilities

	// StartFailures 是连续启动失败的次数，收到 Initialize_Result 后清零。
	StartFailures int
	// LastStartFailure 是最近一次启动失败的原因；收到 Initialize_Result 后清除。
	LastStartFailure StartFailure
	// StartFailureDetail 是最近一次启动失败的补充说明，例如退出码或 stderr 的最后一行；Diagnose 会把它
	// 脱敏并截断到 300 个字符以内。
	StartFailureDetail string
	// RestartStopped 表示连续启动失败达到 5 次、Supervisor 已停止自动重启，直到下一次 adapter.probe
	// （需求 4.10）。
	RestartStopped bool

	// AuthRequired 表示有请求返回了需要认证的错误，且之后还没有成功的 session/list（需求 4.6）。
	// 进程重启时保留：登录状态属于 Kiro 账户，与进程无关。
	AuthRequired bool
	// SessionListOK 表示当前进程上最近一次 session/list 成功（需求 7.3）。进程重启时清除。
	SessionListOK bool
	// SessionListError 是当前进程上最近一次 session/list 失败（不是认证错误）时的原始说明，Diagnose 会把它
	// 脱敏并截断；最近一次成功或进程重启时清除。
	SessionListError string
}

// NoteRequestError 按一次失败请求的类别更新输入：需要认证时置 AuthRequired（需求 4.6）；额度用尽与其他
// 错误不改变任何字段，诊断保持原样（需求 7.13）。
func (in *DiagnosticInput) NoteRequestError(kind RequestErrorKind) {
	if kind == RequestErrorAuth {
		in.AuthRequired = true
	}
}

// NoteSessionList 记录当前进程上一次 session/list 的结果，err 为 nil 表示成功，kind 是失败时错误的类别。
// 成功时清除 AuthRequired 与 SessionListError 并置 SessionListOK，诊断随之变为 ready：用户登录后重新检查，
// adapter.probe 在后台发起的 session/list 成功即恢复（需求 7.3）。需要认证的失败等同 NoteRequestError；
// 额度用尽不改变任何字段（需求 7.13）；其他失败记下原因，诊断变为 unavailable。
func (in *DiagnosticInput) NoteSessionList(err error, kind RequestErrorKind) {
	switch {
	case err == nil:
		in.AuthRequired = false
		in.SessionListOK = true
		in.SessionListError = ""
	case kind == RequestErrorAuth:
		in.AuthRequired = true
		in.SessionListOK = false
		in.SessionListError = ""
	case kind == RequestErrorUsageLimit:
		// 额度只影响 Turn，不进诊断。
	default:
		in.SessionListOK = false
		in.SessionListError = err.Error()
		if in.SessionListError == "" {
			in.SessionListError = "未知错误"
		}
	}
}

// DiagnosticReport 是诊断映射的结果，adapter.probe 把三个字段原样放进 Capability 的 Available、
// UnavailableReason 与 Diagnostics。
type DiagnosticReport struct {
	// Available 只在诊断为 ready 时为 true（需求 7.3）。
	Available bool
	// UnavailableReason 在 Available 为 false 时等于 Diagnostic.Summary，否则为空（需求 7.9）。
	UnavailableReason string
	// Diagnostic 是 Agent_Diagnostic。每次调用 Diagnose 都返回新的 Actions 与 Facts，调用方可以修改。
	Diagnostic pluginbridge.Diagnostic
}

// Diagnose 把运行状态映射为 Agent_Diagnostic（设计 Diagnostics Mapping，需求 7.2–7.9）。component 固定为
// "Kiro CLI"；找到 kiro-cli 时 actual_version 为 in.Version；facts 总有 installed、running、transport 与
// transport_reachable；非 ready 状态都有中文 summary、detail 与含 recheck 的 actions。summary、detail 与
// UnavailableReason 经 r 脱敏，家目录替换为 ~（需求 20.4）；r 为 nil 时用 redact.Default()。
func Diagnose(in DiagnosticInput, r *redact.Redactor) DiagnosticReport {
	if r == nil {
		r = redact.Default()
	}
	e := diagClassify(in, r)
	d := pluginbridge.Diagnostic{
		State:     e.state,
		Code:      e.code,
		Summary:   r.Text(e.summary),
		Detail:    r.Text(e.detail),
		Component: DiagnosticComponent,
		Actions:   e.actions,
		Facts: map[string]any{
			"installed":           e.installed,
			"running":             e.running,
			"transport":           DiagnosticTransport,
			"transport_reachable": e.reachable,
		},
	}
	if v := strings.TrimSpace(in.Version); e.installed && versionValid(v) {
		d.ActualVersion = v
	}
	rep := DiagnosticReport{Available: e.state == DiagStateReady, Diagnostic: d}
	if !rep.Available {
		rep.UnavailableReason = d.Summary
	}
	return rep
}

// diagEntry 是一种诊断情形：state、code、未脱敏的文字、actions 与 facts 中的三个布尔值。
type diagEntry struct {
	state, code     string
	summary, detail string
	actions         []string
	installed       bool
	running         bool
	reachable       bool
}

// diagRecheck 返回只含 recheck 的 actions；每次返回新的切片。
func diagRecheck() []string { return []string{DiagActionRecheck} }

// diagClassify 按 DiagnosticInput 说明中的优先级选出诊断情形。
func diagClassify(in DiagnosticInput, r *redact.Redactor) diagEntry {
	if in.Phase == ProcessInitialized {
		return diagInitialized(in, r)
	}
	if in.LocateErr != nil {
		return diagNotInstalled(in.LocateErr, r)
	}
	if in.Phase == ProcessStarting {
		return diagEntry{
			state:   DiagStateConnecting,
			code:    DiagCodeRuntimeConnecting,
			summary: "正在启动 Kiro CLI，请稍候",
			detail: "插件已启动 kiro-cli acp --agent-engine=v3，正在等待它完成初始化，通常几秒内即可就绪。" +
				"长时间停留在此状态时，请重新检查。",
			actions:   diagRecheck(),
			installed: true,
			running:   true,
		}
	}
	return diagStopped(in, r)
}

// diagInitialized 处理已返回 Initialize_Result 的进程。
func diagInitialized(in DiagnosticInput, r *redact.Redactor) diagEntry {
	e := diagEntry{actions: diagRecheck(), installed: true, running: true, reachable: true}
	switch missing := in.Capabilities.missing(); {
	case len(missing) > 0:
		list := diagJoin(missing)
		e.state, e.code = DiagStateIncompatible, DiagCodeCapabilityMissing
		e.summary = fmt.Sprintf("Kiro CLI 版本不兼容：缺少%s能力，请升级 Kiro CLI", list)
		e.detail = fmt.Sprintf("%s 的 initialize 结果没有声明%s能力，插件需要用它们列出、继续并关闭会话。"+
			"请在终端运行 kiro-cli update 升级 Kiro CLI，然后重新检查。", diagCLIName(in.Version), list)
	case in.AuthRequired:
		e.state, e.code = DiagStateNeedsConfiguration, DiagCodeAuthRequired
		e.summary = "需要登录 Kiro：请在终端运行 kiro-cli login"
		e.detail = "Kiro CLI 尚未登录或登录已失效，Kiro 拒绝了插件的请求。请在终端运行 kiro-cli login 完成登录，然后重新检查。"
	case in.SessionListOK:
		e.state, e.code, e.actions = DiagStateReady, DiagCodeReady, nil
		e.summary = "Kiro CLI 已连接"
		e.detail = diagCLIName(in.Version) + " 已就绪。"
	case in.SessionListError != "":
		e.state, e.code = DiagStateUnavailable, DiagCodeRuntimeUnavailable
		e.summary = "Kiro CLI 读取会话列表失败，请稍后重新检查"
		e.detail = fmt.Sprintf("Kiro CLI 已启动，但读取会话列表失败：%s。请稍后重新检查。", diagFragment(r, in.SessionListError))
	default:
		e.state, e.code = DiagStateConnecting, DiagCodeRuntimeConnecting
		e.summary = "正在连接 Kiro CLI，请稍候"
		e.detail = "Kiro CLI 已启动，插件正在读取会话列表以确认连接可用。长时间停留在此状态时，请重新检查。"
	}
	return e
}

// diagNotInstalled 处理定位失败（需求 3.3、3.4）。
func diagNotInstalled(err error, r *redact.Redactor) diagEntry {
	msg := diagFragment(r, err.Error())
	var le *LocateError
	if errors.As(err, &le) && le.Code == LocateLocationInvalid {
		if msg == "" {
			msg = "环境变量 " + EnvKiroCLI + " 指向的文件不可用"
		}
		return diagEntry{
			state:   DiagStateNotInstalled,
			code:    DiagCodeLocationInvalid,
			summary: "环境变量 " + EnvKiroCLI + " 指定的 kiro-cli 路径无效，请修正或删除该变量",
			detail: msg + "。请把 " + EnvKiroCLI + " 改为 kiro-cli 可执行文件的完整路径，" +
				"或删除该变量让插件在 PATH 与默认安装位置中查找，然后重新检查。",
			actions: []string{DiagActionLocateAgent, DiagActionRecheck},
		}
	}
	if msg == "" {
		msg = "在 PATH 与默认安装位置中都没有找到 kiro-cli"
	}
	return diagEntry{
		state:   DiagStateNotInstalled,
		code:    DiagCodeProgramNotFound,
		summary: "未找到 Kiro CLI，请先安装 Kiro CLI",
		detail: msg + "。请按 Kiro CLI 官方安装文档 " + KiroCLIInstallDocsURL + " 安装并登录 Kiro CLI；" +
			"如果 kiro-cli 装在其他位置，请把环境变量 " + EnvKiroCLI + " 设为它的完整路径" +
			"（例如在 Hub 配置文件的 bridge.plugins.kiro.env 中设置）。完成后重新检查。",
		actions: []string{DiagActionOpenDownload, DiagActionRecheck},
	}
}

// diagStopped 处理已找到 kiro-cli、但进程不在运行的情形。
func diagStopped(in DiagnosticInput, r *redact.Redactor) diagEntry {
	e := diagEntry{actions: diagRecheck(), installed: true}
	reason := diagStartFailureReason(in, r)
	switch {
	case in.LastStartFailure == StartFailureEngineRejected:
		e.state, e.code = DiagStateIncompatible, DiagCodeEngineUnsupported
		e.summary = "Kiro CLI 版本过旧，不支持 V3 引擎，请升级 Kiro CLI"
		e.detail = diagCLIName(in.Version) + " 拒绝了启动参数 --agent-engine=v3，插件只支持 Kiro CLI 的 V3 引擎。" +
			"请在终端运行 kiro-cli update 升级 Kiro CLI，然后重新检查。" + diagExtra(in, r)
	case in.RestartStopped:
		e.state, e.code = DiagStateUnavailable, DiagCodeRuntimeUnavailable
		e.summary = "Kiro CLI 多次启动失败，已停止自动重启"
		if in.StartFailures > 0 {
			e.summary = fmt.Sprintf("Kiro CLI 连续 %d 次启动失败，已停止自动重启", in.StartFailures)
		}
		e.detail = diagReasonSentence(reason) +
			"请确认在终端中能正常运行 kiro-cli，然后重新检查，插件会再次尝试启动。"
	case in.LastStartFailure == StartFailureInitTimeout:
		e.state, e.code = DiagStateUnavailable, DiagCodeRuntimeUnavailable
		e.summary = "Kiro CLI 启动超时：" + diagInitTimeoutText + "内没有完成初始化"
		e.detail = "Kiro CLI 启动后 " + diagInitTimeoutText + "内没有返回初始化结果，插件已结束该进程，下一次需要 Kiro CLI 时会重新启动。" +
			"请确认在终端中能正常运行 kiro-cli，然后重新检查。" + diagExtra(in, r)
	case in.StartFailures > 0:
		e.state, e.code = DiagStateConnecting, DiagCodeRuntimeConnecting
		e.summary = "Kiro CLI 启动失败，正在重试"
		e.detail = fmt.Sprintf("Kiro CLI 已连续 %d 次启动失败，插件会在下一次需要时自动重试，连续失败 %d 次后停止。",
			in.StartFailures, diagMaxStartFailures) + diagReasonSentence(reason) +
			"长时间停留在此状态时，请确认在终端中能正常运行 kiro-cli，然后重新检查。"
	default:
		e.state, e.code = DiagStateConnecting, DiagCodeRuntimeConnecting
		e.summary = "正在启动 Kiro CLI，请稍候"
		e.detail = "插件会在后台启动 kiro-cli acp --agent-engine=v3，通常几秒内即可就绪。长时间停留在此状态时，请重新检查。"
	}
	return e
}

// diagStartFailureReason 返回最近一次启动失败的原因（含补充说明），没有时返回空串。
func diagStartFailureReason(in DiagnosticInput, r *redact.Redactor) string {
	var reason string
	switch in.LastStartFailure {
	case StartFailureEngineRejected:
		reason = "kiro-cli 拒绝了 --agent-engine=v3 参数"
	case StartFailureInitTimeout:
		reason = "启动后 " + diagInitTimeoutText + "内没有返回初始化结果"
	case StartFailureExited:
		reason = "进程没有启动成功，或在返回初始化结果之前退出"
	}
	extra := diagFragment(r, in.StartFailureDetail)
	switch {
	case extra == "":
		return reason
	case reason == "":
		return extra
	}
	return reason + "（" + extra + "）"
}

// diagReasonSentence 把原因写成“最近一次的原因：……。”，原因为空时返回空串。
func diagReasonSentence(reason string) string {
	if reason == "" {
		return ""
	}
	return "最近一次的原因：" + reason + "。"
}

// diagExtra 把 StartFailureDetail 写成“补充信息：……。”，为空时返回空串。
func diagExtra(in DiagnosticInput, r *redact.Redactor) string {
	extra := diagFragment(r, in.StartFailureDetail)
	if extra == "" {
		return ""
	}
	return "补充信息：" + extra + "。"
}

// diagCLIName 返回带版本号的程序名，例如“Kiro CLI 3.7.0”；版本未知时为“Kiro CLI”。
func diagCLIName(version string) string {
	if v := strings.TrimSpace(version); versionValid(v) {
		return "Kiro CLI " + v
	}
	return "Kiro CLI"
}

// diagJoin 用“、”与“和”连接各项，例如“甲、乙和丙”。
func diagJoin(items []string) string {
	if len(items) <= 1 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], "、") + "和" + items[len(items)-1]
}

// diagFragment 把嵌入 detail 的动态说明整理为一行：先脱敏并删除控制字符与终端转义序列，再截断到
// diagFragmentRunes 个字符以内，并去掉末尾的句号，由外层的文字补上标点。
func diagFragment(r *redact.Redactor, s string) string {
	s = strings.TrimSpace(r.StderrLine(s))
	s = strings.TrimRight(s, "。. ")
	if utf8.RuneCountInString(s) <= diagFragmentRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == diagFragmentRunes-1 {
			return s[:i] + "…"
		}
		n++
	}
	return s
}
