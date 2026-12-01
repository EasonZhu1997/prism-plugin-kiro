package kiro

// 本文件以合成的 *ACPError 测试 -32000 错误的分类与映射（acperror.go），覆盖 Fake 不便构造的边界：
// 其他错误码、data 中没有 errorType、经 %w 包装的错误与持有方名称的各种写法。

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// clientTestHeldMessage 是实测 SessionHeldElsewhereError 的 message 形状。
func clientTestHeldMessage(holder string) string {
	return "This session is loaded in another program, " + holder + " (pid 4242), which owns its execution. Close the session there to drive it from here."
}

// 覆盖：需求 9.4、4.6、7.13（-32000 错误按 data.errorType 分类，没有 errorType 时按 message 识别令牌无效与刷新失败；
// errorType 优先于 message；其他错误码不分类；分类后的错误仍可经 errors.As 取得原始 *ACPError，经 %w 包装后照样识别）
func TestClientErrorClassification(t *testing.T) {
	data := func(s string) json.RawMessage { return json.RawMessage(s) }
	cases := []struct {
		name string
		err  *ACPError
		kind ErrorKind
		msg  string // 分类后的 Error()；其他错误为空
	}{
		{"会话占用", &ACPError{Method: MethodSessionPrompt, Code: CodeServerError, Message: clientTestHeldMessage("Kiro IDE"),
			Data: data(`{"errorType":"SessionHeldElsewhereError","retryErrorType":"CLIENT_ERROR"}`)},
			ErrorKindSessionHeldElsewhere, "该会话正由其他 Kiro 客户端（Kiro IDE）打开，请先在那边关闭该会话，或在 Prism 中新建会话"},
		{"额度用尽", &ACPError{Method: MethodSessionPrompt, Code: CodeServerError,
			Message: "You've reached your monthly usage limit. Please return next month to continue building. (Request ID: 00000000-0000-4000-8000-000000000000)",
			Data:    data(`{"actions":["upgradePlan"],"errorType":"UsageLimitReachedError","requestId":"00000000-0000-4000-8000-000000000000","retryErrorType":"CLIENT_ERROR"}`)},
			ErrorKindUsageLimitReached, "Kiro 账户本月用量已达上限，请升级套餐或下月再试"},
		{"未登录", &ACPError{Method: MethodSessionPrompt, Code: CodeServerError, Message: "Sign in to Kiro to send a prompt.",
			Data: data(`{"errorType":"SignInRequiredError","retryErrorType":"CLIENT_ERROR"}`)},
			ErrorKindAuthRequired, "需要登录 Kiro：请在终端运行 kiro-cli login 后重试"},
		{"令牌无效（没有 data）", &ACPError{Method: MethodSessionList, Code: CodeServerError, Message: "Authentication token is invalid: token expired"},
			ErrorKindAuthRequired, "需要登录 Kiro：请在终端运行 kiro-cli login 后重试"},
		{"刷新失败（没有 data）", &ACPError{Method: MethodSessionNew, Code: CodeServerError, Message: "Auth refresh callback failed: refresh token expired"},
			ErrorKindAuthRequired, "需要登录 Kiro：请在终端运行 kiro-cli login 后重试"},
		{"data 中没有 errorType 时按 message", &ACPError{Code: CodeServerError, Message: "  Authentication token is invalid: x",
			Data: data(`{"retryErrorType":"CLIENT_ERROR"}`)}, ErrorKindAuthRequired, "需要登录 Kiro：请在终端运行 kiro-cli login 后重试"},
		{"errorType 优先于 message", &ACPError{Code: CodeServerError, Message: "Authentication token is invalid: x",
			Data: data(`{"errorType":"ValidationError"}`)}, ErrorKindOther, ""},
		{"其他 errorType", &ACPError{Code: CodeServerError, Message: "Something else", Data: data(`{"errorType":"ThrottlingError"}`)}, ErrorKindOther, ""},
		{"没有 data 的其他 message", &ACPError{Code: CodeServerError, Message: "Internal failure"}, ErrorKindOther, ""},
		{"其他错误码不分类", &ACPError{Code: CodeInternalError, Message: "Internal error", Data: data(`{"errorType":"UsageLimitReachedError"}`)}, ErrorKindOther, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mapped := MapACPError(c.err)
			if got := ClassifyError(mapped); got != c.kind {
				t.Errorf("映射后的分类 = %q，应为 %q", got, c.kind)
			}
			if got := ClassifyError(c.err); got != c.kind {
				t.Errorf("未映射的 *ACPError 分类 = %q，应为 %q", got, c.kind)
			}
			if got := ClassifyError(fmt.Errorf("加载会话失败：%w", mapped)); got != c.kind {
				t.Errorf("经 %%w 包装后的分类 = %q", got)
			}
			if c.kind == ErrorKindOther {
				if mapped != error(c.err) {
					t.Errorf("其他错误应原样返回：%v", mapped)
				}
				return
			}
			if mapped.Error() != c.msg {
				t.Errorf("Error() = %q，应为 %q", mapped.Error(), c.msg)
			}
			var acp *ACPError
			if !errors.As(mapped, &acp) || acp != c.err {
				t.Errorf("分类后的错误应能取回原始 *ACPError")
			}
			if again := MapACPError(mapped); again != mapped {
				t.Errorf("已分类的错误应原样返回")
			}
			if strings.Contains(mapped.Error(), "4242") || strings.Contains(mapped.Error(), "Request ID") {
				t.Errorf("提示不应含 pid 或原始 message：%q", mapped.Error())
			}
		})
	}

	if ClassifyError(nil) != ErrorKindNone || MapACPError(nil) != nil {
		t.Errorf("nil 错误应保持为 nil")
	}
	plain := errors.New("与 Kiro CLI 的 ACP 连接已关闭")
	if ClassifyError(plain) != ErrorKindOther || MapACPError(plain) != plain {
		t.Errorf("非 ACP 错误应为 other 且原样返回")
	}
	if errors.Unwrap(&SessionHeldElsewhereError{}) != nil || errors.Unwrap(&AuthRequiredError{}) != nil {
		t.Errorf("没有原始错误时 Unwrap 应返回 nil")
	}

	nae := &NotAdvertisedError{Method: MethodSessionClose}
	if !errors.Is(nae, ErrNotAdvertised) || !errors.Is(fmt.Errorf("关闭失败：%w", nae), ErrNotAdvertised) ||
		!strings.Contains(nae.Error(), MethodSessionClose) || !clientTestHasHan(nae.Error()) {
		t.Errorf("NotAdvertisedError = %q", nae.Error())
	}
	img := &NotAdvertisedError{Method: MethodSessionPrompt, Feature: "图片 prompt（promptCapabilities.image）"}
	if !strings.Contains(img.Error(), "图片 prompt") {
		t.Errorf("缺少能力的说明 = %q", img.Error())
	}
}

// 覆盖：需求 9.4（从 SessionHeldElsewhereError 的 message 中解析持有方的 clientInfo 名称并丢弃 pid；名称为空、
// 过长、含控制字符或 message 形状不符时视为无法解析，提示省略括号）
func TestClientHolderNameParsing(t *testing.T) {
	cases := []struct{ name, message, want string }{
		{"实测形状", clientTestHeldMessage("Kiro IDE"), "Kiro IDE"},
		{"插件自己", clientTestHeldMessage("prism-plugin-kiro"), "prism-plugin-kiro"},
		{"名称带括号", clientTestHeldMessage("Foo (beta)"), "Foo (beta)"},
		{"名称两侧有空白", clientTestHeldMessage("  kiro-cli "), "kiro-cli"},
		{"没有 pid", "This session is loaded in another program, which owns its execution.", ""},
		{"名称为空", clientTestHeldMessage(" "), ""},
		{"名称含控制字符", clientTestHeldMessage("Kiro\tIDE"), ""},
		{"名称跨行", clientTestHeldMessage("Kiro\nIDE"), ""},
		{"名称过长", clientTestHeldMessage(strings.Repeat("长", maxHolderNameRunes+1)), ""},
		{"空 message", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := holderName(c.message)
			if got != c.want {
				t.Fatalf("holderName = %q，应为 %q", got, c.want)
			}
			msg := (&SessionHeldElsewhereError{Holder: got}).Error()
			if strings.Contains(msg, "4242") || strings.Contains(msg, "pid") {
				t.Errorf("提示不应含 pid：%q", msg)
			}
			if (got == "") == strings.Contains(msg, "（") {
				t.Errorf("提示 = %q：名称无法解析时应省略括号，否则应带名称", msg)
			}
		})
	}
}
