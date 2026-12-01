package adapter

// 本文件是适配器统一的错误构造，以及 Kiro 侧错误到 Hub 错误的映射（任务 17.1；设计 Error Handling 的“错误码与前缀
// 约定”与“-32000 错误分类”）。各方法组返回给 Hub 的错误都经这里构造：
//
//   - 错误码：session_in_use 与 session_busy 经 bridgeserver.NewError 携带，bridgeserver 用 CodeOf 在错误链上找到它并
//     写入 error.code；其余错误的 error.code 为 adapter_error。经 fmt.Errorf 的 %w 包装后错误码仍然有效，error.message
//     取最外层错误的 Error()。
//   - 前缀：control_target_stale: 与 draft_stale 写在消息文本里，Hub 按文本识别（controlFailureCode、
//     isExplicitDraftStaleError）。staleTarget 的消息以前缀开头，不要在它外面再包一层文字；draftStale 的消息含 draft_stale。
//   - 消息是给用户看的中文；原始错误留在错误链上（errors.Is、errors.As 可用，例如 kiro.ErrSessionBusy、
//     *kiro.SessionHeldElsewhereError），除“其他错误”附带的脱敏原文外不进消息。
//   - 脱敏：bridgeserver 写出响应前会再脱敏一次，但 history.stream 的 error 事件与 Plugin_Event 不经过它，放进事件的文本
//     要先经 a.red 脱敏（mapError 的结果已脱敏）。
//   - 已经是中文、给用户看的参数错误（例如 attachments.go 的 *attachmentError）直接返回，不经 mapError。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	// staleTargetPrefix 是目标过期错误的前缀：会话不在 session/list 中、草稿目标不在 Option_Catalog 中、审批 ActionID 不是
	// 待处理的 optionId、切换目标不在公布的选项中（需求 8.9、12.4、16.7、18.10）。
	staleTargetPrefix = "control_target_stale:"
	// draftStaleMarker 出现在草稿过期错误的消息中：草稿不存在、创建超过 30 分钟或已用不同的首条消息开始（需求 12.10）。
	draftStaleMarker = "draft_stale"
	// errorDetailRunes 是“其他错误”附带的原始说明的字符上限。
	errorDetailRunes = 500
)

// errNotImplemented 是骨架阶段桩方法返回的错误的哨兵值：notImplemented 的结果满足 errors.Is(err, errNotImplemented)。
var errNotImplemented = errors.New("尚未实现")

// hubError 是返回给 Hub 的错误。message 是完整的中文消息（即 error.message）；coded 是 bridgeserver.NewError 创建的
// 带错误码的错误（没有错误码时为 nil），bridgeserver.CodeOf 经 errors.As 在错误链上找到它；cause 是原始错误，只供
// errors.Is 与 errors.As 判断。
type hubError struct {
	message string
	coded   error
	cause   error
}

func (e *hubError) Error() string { return e.message }

// Unwrap 返回带错误码的错误与原始错误（先后顺序固定：CodeOf 先找到本错误自己的错误码）。
func (e *hubError) Unwrap() []error {
	var out []error
	if e.coded != nil {
		out = append(out, e.coded)
	}
	if e.cause != nil {
		out = append(out, e.cause)
	}
	return out
}

// newHubError 返回消息为 message 的 Hub 错误：code 非空时写入 error.code（例如 bridgeserver.CodeSessionBusy），为空时
// error.code 为 adapter_error；cause 可以为 nil。
func newHubError(code, message string, cause error) error {
	e := &hubError{message: message, cause: cause}
	if strings.TrimSpace(code) != "" {
		e.coded = bridgeserver.NewError(code, message)
	}
	return e
}

// notImplemented 返回桩方法的错误“<name> 尚未实现”，满足 errors.Is(err, errNotImplemented)。只在骨架阶段使用。
func notImplemented(name string) error {
	return newHubError("", name+" 尚未实现", errNotImplemented)
}

// invalidParams 返回参数错误“参数错误：<说明>”，例如消息既无文本也无附件、新建会话的 Cwd 无效、rename 的名称为空
// （需求 10.10、12.12、19.2）。调用方在发出任何 ACP 请求之前返回它。
func invalidParams(format string, args ...any) error {
	return newHubError("", "参数错误："+fmt.Sprintf(format, args...), nil)
}

// staleTarget 返回以 control_target_stale: 开头的目标过期错误（需求 8.9、12.4、16.7、18.10），调用方不再调用 Kiro CLI。
func staleTarget(format string, args ...any) error {
	return newHubError("", staleTargetPrefix+" "+fmt.Sprintf(format, args...), nil)
}

// draftStale 返回含 draft_stale 的草稿过期错误（需求 12.10）。
func draftStale(format string, args ...any) error {
	return newHubError("", draftStaleMarker+": "+fmt.Sprintf(format, args...), nil)
}

// sessionBusy 返回 code 为 session_busy 的错误（需求 10.8、19.4）：忙会话且不支持 steer 的 send，或删除有 Active_Turn
// 的会话。message 说明原因并提示等待当前任务结束或先中断任务；cause 可以为 nil。
func sessionBusy(message string, cause error) error {
	return newHubError(bridgeserver.CodeSessionBusy, message, cause)
}

// sessionInUse 返回 code 为 session_in_use 的错误（需求 9.4，设计 D1）：消息为“该会话正由其他 Kiro 客户端（<持有方
// clientInfo 名称>）打开，请先在那边关闭该会话，或在 Prism 中新建会话”，持有方名称无法解析时省略括号，从不包含 pid。
func sessionInUse(held *kiro.SessionHeldElsewhereError) error {
	if held == nil {
		held = &kiro.SessionHeldElsewhereError{}
	}
	return newHubError(bridgeserver.CodeSessionInUse, held.Error(), held)
}

// errSessionNotFound 返回会话不在 session/list 中的目标过期错误（需求 8.9）。
func errSessionNotFound(sessionID string) error {
	return staleTarget("会话 %s 不存在或已被删除，请刷新会话列表", sessionID)
}

// unsupportedAction 返回动作不受支持的中文错误，列出受支持的动作（需求 18.12）。kind 是动作的类别，例如“会话控制”
// 或“草稿控制”。
func unsupportedAction(kind, action string, supported []string) error {
	return newHubError("", fmt.Sprintf("不支持的%s动作“%s”，支持的动作：%s", kind, action, strings.Join(supported, "、")), nil)
}

// isStaleTarget 报告 err 的消息是否以 control_target_stale: 开头。
func isStaleTarget(err error) bool {
	return err != nil && strings.HasPrefix(strings.TrimSpace(err.Error()), staleTargetPrefix)
}

// isDraftStale 报告 err 的消息是否含 draft_stale。
func isDraftStale(err error) bool {
	return err != nil && strings.Contains(err.Error(), draftStaleMarker)
}

// mapError 把 kiro 包与 context 的错误映射为返回给 Hub 的错误（设计 Error Handling）。what 是失败的操作，例如“发送消息”
// “读取 Kiro 会话列表”“切换模型”，用于组成“<what>失败：<原因>”；为空时只给出原因。已经是本文件构造的错误时原样返回，
// 因此可以重复调用。映射规则：
//
//   - *kiro.SessionHeldElsewhereError → session_in_use，消息为设计 D1 的提示（sessionInUse）。
//   - *kiro.SessionBusyError（kiro.ErrSessionBusy）→ session_busy，提示等待当前任务结束或先中断任务。
//   - *kiro.UsageLimitReachedError → 固定提示“Kiro 账户本月用量已达上限，请升级套餐或下月再试”（需求 14.12）。
//   - *kiro.AuthRequiredError → “需要登录 Kiro：请在终端运行 kiro-cli login 后重试”（需求 4.6）。
//   - kiro.ErrApprovalNotPending、kiro.ErrApprovalOptionInvalid → 以 control_target_stale: 开头（需求 16.7）。
//   - *kiro.NotAdvertisedError → 它的中文说明（需求 5.6）。
//   - kiro.ErrLoadTimeout → “加载会话超时，Kiro CLI 没有在期限内打开该会话”（需求 10.6）。
//   - kiro.ErrSessionManagerClosed → “插件正在关闭，不再接受新的会话操作”。
//   - *kiro.UnavailableError → “<what>失败：<诊断的 summary>”。
//   - kiro.ErrConnClosed → “<what>失败：与 Kiro CLI 的连接已断开，请稍后重试”。
//   - context.DeadlineExceeded → “<what>超时：Kiro CLI 没有在期限内响应，请稍后重试”；context.Canceled → “<what>已取消”。
//   - 其他（含其他 *kiro.ACPError）→ “<what>失败：<脱敏并截断后的原始说明>”（需求 10.5、18.11）。
//
// 除 session_in_use 与 session_busy 外，error.code 都是 adapter_error。
func (a *Adapter) mapError(err error, what string) error {
	if err == nil {
		return nil
	}
	var hub *hubError
	if errors.As(err, &hub) {
		return err
	}
	var (
		held    *kiro.SessionHeldElsewhereError
		busy    *kiro.SessionBusyError
		usage   *kiro.UsageLimitReachedError
		auth    *kiro.AuthRequiredError
		notAdv  *kiro.NotAdvertisedError
		unavail *kiro.UnavailableError
	)
	switch {
	case errors.As(err, &held):
		return newHubError(bridgeserver.CodeSessionInUse, held.Error(), err)
	case errors.As(err, &busy), errors.Is(err, kiro.ErrSessionBusy):
		return sessionBusy(kiro.ErrSessionBusy.Error(), err)
	case errors.As(err, &usage):
		return newHubError("", usage.Error(), err)
	case errors.As(err, &auth):
		return newHubError("", auth.Error(), err)
	case errors.Is(err, kiro.ErrApprovalNotPending):
		return newHubError("", staleTargetPrefix+" "+kiro.ErrApprovalNotPending.Error(), err)
	case errors.Is(err, kiro.ErrApprovalOptionInvalid):
		return newHubError("", staleTargetPrefix+" "+kiro.ErrApprovalOptionInvalid.Error(), err)
	case errors.As(err, &notAdv):
		return newHubError("", a.red.Text(notAdv.Error()), err)
	case errors.Is(err, kiro.ErrLoadTimeout):
		return newHubError("", kiro.ErrLoadTimeout.Error(), err)
	case errors.Is(err, kiro.ErrSessionManagerClosed):
		return newHubError("", kiro.ErrSessionManagerClosed.Error(), err)
	case errors.As(err, &unavail):
		return newHubError("", failedText(what, a.red.Text(unavail.Reason)), err)
	case errors.Is(err, kiro.ErrConnClosed):
		return newHubError("", failedText(what, "与 Kiro CLI 的连接已断开，请稍后重试"), err)
	case errors.Is(err, context.DeadlineExceeded):
		return newHubError("", timeoutText(what), err)
	case errors.Is(err, context.Canceled):
		return newHubError("", canceledText(what), err)
	}
	return newHubError("", failedText(what, truncateText(a.red.Text(err.Error()), errorDetailRunes)), err)
}

// failedText 返回“<what>失败：<detail>”；what 为空时只返回 detail。
func failedText(what, detail string) string {
	if what == "" {
		return detail
	}
	return what + "失败：" + detail
}

func timeoutText(what string) string {
	const reason = "Kiro CLI 没有在期限内响应，请稍后重试"
	if what == "" {
		return "操作超时：" + reason
	}
	return what + "超时：" + reason
}

func canceledText(what string) string {
	if what == "" {
		return "操作已取消"
	}
	return what + "已取消"
}
