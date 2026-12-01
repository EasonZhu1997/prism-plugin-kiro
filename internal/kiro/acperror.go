package kiro

// 本文件对 Kiro CLI 返回的 JSON-RPC 错误做语义分类（设计 Error Handling 的“-32000 错误分类”，
// docs/CONTRACT.md 的“-32000 错误的区分”，检查点 6 的 D1、D6）。kiro-cli 把会话占用、额度用尽与认证
// 错误都报成 -32000，只能按 data.errorType 区分；没有 errorType 时按 message 识别认证错误：
//
//   - SessionHeldElsewhereError：会话的占用由其他 Kiro 客户端持有，prompt 被拒（对应 PluginBridge 错误码
//     session_in_use）。从 message 中解析出持有方的 clientInfo 名称，丢弃 pid。
//   - UsageLimitReachedError：账户本月用量已达上限。只影响该 Turn，不改变诊断（需求 7.13）。
//   - 需要认证：SignInRequiredError，或 message 以 Authentication token is invalid、Auth refresh callback
//     failed 开头（推测，源码）。诊断转为 needs_configuration（需求 4.6）。
//   - 其他：保留 *ACPError，由上层给出中文说明与脱敏后的原始 message。
//
// 分类后的错误类型都以 Unwrap 返回原始的 *ACPError，errors.As 仍可取得 code、message 与 data；
// 它们的 Error 返回给用户看的中文提示，不含 pid 与原始 message。

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// CodeServerError 是 Kiro CLI 报告会话占用、额度用尽与认证错误时共用的 JSON-RPC 错误码。
const CodeServerError = -32000

// 用于分类的 data.errorType 与 message 前缀（取自实测与 kiro-cli 3.7.0 的内置引擎源码）。
const (
	errorTypeSessionHeldElsewhere = "SessionHeldElsewhereError"
	errorTypeUsageLimitReached    = "UsageLimitReachedError"
	errorTypeSignInRequired       = "SignInRequiredError"
)

var authMessagePrefixes = []string{"Authentication token is invalid", "Auth refresh callback failed"}

// 返回给用户的中文提示。会话占用的提示见 SessionHeldElsewhereError.Error。
const (
	msgUsageLimitReached = "Kiro 账户本月用量已达上限，请升级套餐或下月再试"
	msgAuthRequired      = "需要登录 Kiro：请在终端运行 kiro-cli login 后重试"
)

// ErrorKind 是错误的分类。
type ErrorKind string

const (
	// ErrorKindNone 表示没有错误（err 为 nil）。
	ErrorKindNone ErrorKind = ""
	// ErrorKindOther 是其余错误：其他 errorType 或 message 的 -32000 错误、其他错误码、连接错误等。
	ErrorKindOther ErrorKind = "other"
	// ErrorKindSessionHeldElsewhere 是 SessionHeldElsewhereError（对应 session_in_use）。
	ErrorKindSessionHeldElsewhere ErrorKind = "session_held_elsewhere"
	// ErrorKindUsageLimitReached 是 UsageLimitReachedError。
	ErrorKindUsageLimitReached ErrorKind = "usage_limit_reached"
	// ErrorKindAuthRequired 是需要认证的错误（SignInRequiredError、令牌无效或刷新失败）。
	ErrorKindAuthRequired ErrorKind = "auth_required"
)

// SessionHeldElsewhereError 表示会话的占用（Session_Lease）由其他 Kiro 客户端持有，session/prompt 被拒
// （data.errorType 为 SessionHeldElsewhereError，之前没有任何更新，不调用模型）。适配器以错误码
// session_in_use 返回 Hub，消息即 Error()，并关闭插件一侧的会话（需求 9.4，设计 D1）。
type SessionHeldElsewhereError struct {
	// Holder 是持有方的 clientInfo 名称，取自 message 中 “loaded in another program, <名称> (pid <pid>)”
	// 的名称部分；无法解析时为空。pid 一律丢弃。
	Holder string
	// ACP 是原始错误；它的 Message 含持有方的 pid，不要外发。
	ACP *ACPError
}

// Error 返回中文提示；Holder 为空时省略括号，从不包含 pid。
func (e *SessionHeldElsewhereError) Error() string {
	if e.Holder == "" {
		return "该会话正由其他 Kiro 客户端打开，请先在那边关闭该会话，或在 Prism 中新建会话"
	}
	return "该会话正由其他 Kiro 客户端（" + e.Holder + "）打开，请先在那边关闭该会话，或在 Prism 中新建会话"
}

// Unwrap 返回原始的 *ACPError。
func (e *SessionHeldElsewhereError) Unwrap() error { return unwrapACP(e.ACP) }

// UsageLimitReachedError 表示 Kiro 账户本月用量已达上限（data.errorType 为 UsageLimitReachedError，实测在
// Prompt_Acknowledgement 之后约 2 秒返回）。Turn 以 run.failed 结束，诊断不变（需求 7.13、14.12）。
type UsageLimitReachedError struct {
	ACP *ACPError
}

// Error 返回固定的中文提示“Kiro 账户本月用量已达上限，请升级套餐或下月再试”。
func (e *UsageLimitReachedError) Error() string { return msgUsageLimitReached }

// Unwrap 返回原始的 *ACPError。
func (e *UsageLimitReachedError) Unwrap() error { return unwrapACP(e.ACP) }

// AuthRequiredError 表示需要登录 Kiro：data.errorType 为 SignInRequiredError，或没有 errorType 而 message
// 表明访问令牌无效、刷新失败。诊断转为 needs_configuration，触发它的 Hub 操作返回 Error() 的提示（需求 4.6）。
// 插件从不代为登录，也不调用认证方法（需求 4.7）。
type AuthRequiredError struct {
	ACP *ACPError
}

// Error 返回提示在终端运行 kiro-cli login 的中文说明。
func (e *AuthRequiredError) Error() string { return msgAuthRequired }

// Unwrap 返回原始的 *ACPError。
func (e *AuthRequiredError) Unwrap() error { return unwrapACP(e.ACP) }

func unwrapACP(e *ACPError) error {
	if e == nil {
		return nil // 避免返回装着 nil 指针的非 nil 接口
	}
	return e
}

// MapACPError 把 err 链上的 *ACPError 按分类换成 *SessionHeldElsewhereError、*UsageLimitReachedError 或
// *AuthRequiredError；err 已经分类、属于其他错误或为 nil 时原样返回。ACPClient 返回的错误都已经过它处理。
func MapACPError(err error) error {
	if err == nil || typedKind(err) != ErrorKindNone {
		return err
	}
	var acp *ACPError
	if !errors.As(err, &acp) {
		return err
	}
	switch classifyACPError(acp) {
	case ErrorKindSessionHeldElsewhere:
		return &SessionHeldElsewhereError{Holder: holderName(acp.Message), ACP: acp}
	case ErrorKindUsageLimitReached:
		return &UsageLimitReachedError{ACP: acp}
	case ErrorKindAuthRequired:
		return &AuthRequiredError{ACP: acp}
	}
	return err
}

// ClassifyError 返回 err 的分类：err 链上分类后的错误类型，或按 code、data.errorType 与 message 对
// 未分类的 *ACPError 分类；其余为 ErrorKindOther，err 为 nil 时为 ErrorKindNone。
func ClassifyError(err error) ErrorKind {
	if err == nil {
		return ErrorKindNone
	}
	if k := typedKind(err); k != ErrorKindNone {
		return k
	}
	var acp *ACPError
	if errors.As(err, &acp) {
		if k := classifyACPError(acp); k != ErrorKindNone {
			return k
		}
	}
	return ErrorKindOther
}

// typedKind 返回 err 链上已分类错误的类别，没有时返回 ErrorKindNone。
func typedKind(err error) ErrorKind {
	var held *SessionHeldElsewhereError
	var usage *UsageLimitReachedError
	var auth *AuthRequiredError
	switch {
	case errors.As(err, &held):
		return ErrorKindSessionHeldElsewhere
	case errors.As(err, &usage):
		return ErrorKindUsageLimitReached
	case errors.As(err, &auth):
		return ErrorKindAuthRequired
	}
	return ErrorKindNone
}

// classifyACPError 对一个 -32000 错误分类：data.errorType 非空时只看它；没有 data 或 data 中没有 errorType 时
// 按 message 识别认证错误。不是 -32000 或无法归入三类时返回 ErrorKindNone。
func classifyACPError(e *ACPError) ErrorKind {
	if e == nil || e.Code != CodeServerError {
		return ErrorKindNone
	}
	switch e.ErrorType() {
	case errorTypeSessionHeldElsewhere:
		return ErrorKindSessionHeldElsewhere
	case errorTypeUsageLimitReached:
		return ErrorKindUsageLimitReached
	case errorTypeSignInRequired:
		return ErrorKindAuthRequired
	case "":
		msg := strings.TrimSpace(e.Message)
		for _, p := range authMessagePrefixes {
			if strings.HasPrefix(msg, p) {
				return ErrorKindAuthRequired
			}
		}
	}
	return ErrorKindNone
}

// holderPattern 匹配 SessionHeldElsewhereError 的 message（实测）：
// “This session is loaded in another program, <名称> (pid <pid>), which owns its execution. ...”。
var holderPattern = regexp.MustCompile(`loaded in another program, (.+?) \(pid [0-9]+\)`)

// maxHolderNameRunes 是持有方名称的字符上限；更长的名称视为无法解析。
const maxHolderNameRunes = 100

// holderName 从 message 中解析持有方的 clientInfo 名称，不含 pid；无法解析、名称为空、过长或含控制字符时返回空串。
func holderName(message string) string {
	m := holderPattern.FindStringSubmatch(message)
	if m == nil {
		return ""
	}
	name := strings.TrimSpace(m[1])
	if name == "" || utf8.RuneCountInString(name) > maxHolderNameRunes || strings.ContainsFunc(name, unicode.IsControl) {
		return ""
	}
	return name
}

// ErrNotAdvertised 表示 Kiro CLI 没有公布所需的方法或能力，请求没有发送（需求 5.6）。
// ACPClient 返回的 *NotAdvertisedError 满足 errors.Is(err, ErrNotAdvertised)。
var ErrNotAdvertised = errors.New("Kiro CLI 没有公布该方法或能力，请求未发送")

// NotAdvertisedError 说明没有公布的方法或能力。标准方法以 Initialize_Result 的能力声明为准，Kiro 扩展方法
// 以 Extension_Method_List 为准。
type NotAdvertisedError struct {
	// Method 是没有公布的方法（可以是以“或”连接的几个候选）。
	Method string
	// Feature 非空时说明方法已公布、但缺少的能力，例如“图片 prompt（promptCapabilities.image）”。
	Feature string
}

// Error 返回中文说明。
func (e *NotAdvertisedError) Error() string {
	if e.Feature != "" {
		return fmt.Sprintf("Kiro CLI 没有声明支持%s，%s 请求未发送", e.Feature, e.Method)
	}
	return fmt.Sprintf("Kiro CLI 没有公布 %s 方法，插件只调用已公布的方法，请求未发送", e.Method)
}

// Is 让 errors.Is(err, ErrNotAdvertised) 成立。
func (e *NotAdvertisedError) Is(target error) bool { return target == ErrNotAdvertised }
