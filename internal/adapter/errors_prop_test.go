// Feature: prism-plugin-kiro, Property 38: -32000 错误按 errorType 分类
// 覆盖：需求 4.6、7.13、9.4、10.5、14.6、14.12

package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"testing/quick"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	errPropSession = "sess_err-prop"
	errPropUsage   = "Kiro 账户本月用量已达上限，请升级套餐或下月再试"
	errPropLogin   = "需要登录 Kiro：请在终端运行 kiro-cli login 后重试"
	errPropUser    = "zqerr" // 合成的本机用户名：脱敏后不得出现在任何外发文本中
)

// errPropKind 是预期的分类（独立于 kiro.ClassifyError 的实现，按设计的规则重写）。
type errPropKind string

const (
	errPropOther errPropKind = "other"
	errPropHeld  errPropKind = "held"
	errPropUsed  errPropKind = "usage"
	errPropAuth  errPropKind = "auth"
)

// errPropCase 是随机的 -32000 错误与到达时机。
type errPropCase struct {
	Code      int
	ErrorType string // data.errorType；HasData 为 false 时无效
	HasData   bool
	Message   string
	Holder    string // 会话占用错误消息中的持有方名称，空表示消息不含可解析的名称
	BeforeAck bool
}

// kind 按设计规则给出预期分类：只有 -32000 才分类；data.errorType 非空时只看它；否则按 message 的前缀识别认证错误。
func (c errPropCase) kind() errPropKind {
	if c.Code != -32000 {
		return errPropOther
	}
	if c.HasData && c.ErrorType != "" {
		switch c.ErrorType {
		case "SessionHeldElsewhereError":
			return errPropHeld
		case "UsageLimitReachedError":
			return errPropUsed
		case "SignInRequiredError":
			return errPropAuth
		}
		return errPropOther
	}
	msg := strings.TrimSpace(c.Message)
	if strings.HasPrefix(msg, "Authentication token is invalid") || strings.HasPrefix(msg, "Auth refresh callback failed") {
		return errPropAuth
	}
	return errPropOther
}

// holderText 是预期的会话占用提示。
func (c errPropCase) holderText() string {
	if c.Holder == "" {
		return "该会话正由其他 Kiro 客户端打开，请先在那边关闭该会话，或在 Prism 中新建会话"
	}
	return "该会话正由其他 Kiro 客户端（" + c.Holder + "）打开，请先在那边关闭该会话，或在 Prism 中新建会话"
}

func (c errPropCase) String() string {
	return fmt.Sprintf("{code=%d errorType=%q data=%v message=%q holder=%q beforeAck=%v kind=%s}", c.Code, c.ErrorType, c.HasData, c.Message, c.Holder, c.BeforeAck, c.kind())
}

// Generate 实现 quick.Generator。
func (errPropCase) Generate(rng *rand.Rand, _ int) reflect.Value {
	c := errPropCase{Code: -32000, BeforeAck: rng.Intn(2) == 0}
	if rng.Intn(5) == 0 {
		c.Code = []int{-32603, -32001, -32602}[rng.Intn(3)]
	}
	messages := []string{
		"Something went wrong while talking to the model",
		"Authentication token is invalid: token expired",
		"  Auth refresh callback failed: refresh token expired",
		"The Authentication token is invalid",
		`Internal error: cannot read C:\Users\` + errPropUser + `\.kiro\sessions\x.json`,
		"Sign in to Kiro to send a prompt.",
		"You've reached your monthly usage limit.",
	}
	c.Message = messages[rng.Intn(len(messages))]
	if rng.Intn(3) != 0 {
		c.HasData = true
		c.ErrorType = []string{"", "SessionHeldElsewhereError", "UsageLimitReachedError", "SignInRequiredError", "SomeOtherError"}[rng.Intn(5)]
	}
	if c.kind() == errPropHeld {
		if rng.Intn(3) != 0 {
			c.Holder = []string{"Kiro IDE", "kiro-cli", "编辑器 A", "JetBrains Plugin"}[rng.Intn(4)]
			c.Message = fmt.Sprintf("This session is loaded in another program, %s (pid %d), which owns its execution. Close it there first.", c.Holder, 70000+rng.Intn(9999))
		} else {
			c.Message = "This session is held elsewhere"
		}
	}
	return reflect.ValueOf(c)
}

// errPropScenario 返回预置一个空闲会话、prompt 以 c 描述的错误结束的场景。
func errPropScenario(c errPropCase) *fakeacp.Scenario {
	spec := &fakeacp.ErrorSpec{Code: c.Code, Message: c.Message}
	if c.HasData {
		data := map[string]any{"retryErrorType": "CLIENT_ERROR"}
		if c.ErrorType != "" {
			data["errorType"] = c.ErrorType
		}
		spec.Data, _ = json.Marshal(data)
	}
	sc := harnessSessionScenario(errPropSession)
	sc.Prompt.Default = &fakeacp.TurnSpec{
		Error: spec, ErrorBeforeAck: c.BeforeAck,
		Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "开始处理"}},
	}
	return sc
}

// errPropDiagnose 模拟入口中 Supervisor 的做法：按 ACPClient 报告给 ConnProvider 的 prompt 错误分类更新诊断输入，再映射诊断。
func errPropDiagnose(h *harness) kiro.DiagnosticReport {
	in := kiro.DiagnosticInput{
		Version: harnessKiroVersion, Phase: kiro.ProcessInitialized,
		Capabilities:  kiro.RequiredCapabilities{LoadSession: true, SessionList: true, SessionClose: true},
		SessionListOK: true,
	}
	for _, call := range h.observed() {
		if call.Method != kiro.MethodSessionPrompt || call.Err == nil {
			continue
		}
		switch kiro.ClassifyError(call.Err) {
		case kiro.ErrorKindAuthRequired:
			in.NoteRequestError(kiro.RequestErrorAuth)
		case kiro.ErrorKindUsageLimitReached:
			in.NoteRequestError(kiro.RequestErrorUsageLimit)
		default:
			in.NoteRequestError(kiro.RequestErrorOther)
		}
	}
	return kiro.Diagnose(in, nil)
}

// 对任意 session/prompt 返回的 -32000 错误（各 data.errorType、没有 data 的各类 message）与到达时机（受理之前或之后）：
// 按 data.errorType（没有时按 message）分类。受理之前的会话占用使 send 返回 session_in_use，消息含持有方名称且不含 pid；
// 额度用尽使 Turn 以 run.failed 结束并带固定提示（受理之前 send 的错误使用同一文本），诊断不变；需要认证的错误使诊断变为
// needs_configuration，操作返回提示 kiro-cli login 的中文错误；其他错误返回脱敏的中文原因。任何情况下被拒的会话都已 session/close。
func TestPropPromptErrorClassification(t *testing.T) {
	prop := func(c errPropCase) bool {
		h := harnessNew(t, errPropScenario(c))
		fail := func(format string, args ...any) bool {
			t.Logf("用例 %s：%s", c, fmt.Sprintf(format, args...))
			return false
		}
		kind := c.kind()
		receipt, err := sendTestCall(h, errPropSession, harnessMessage("你好"))

		var summary string // 终态文本：受理之前为 send 的错误，受理之后为 run.failed 的 summary
		if c.BeforeAck {
			if err == nil || receipt.Accepted {
				return fail("受理之前出错时 send 应返回错误，实际为 %+v、%v", receipt, err)
			}
			summary = err.Error()
			wantCode := bridgeserver.CodeAdapterError
			if kind == errPropHeld {
				wantCode = bridgeserver.CodeSessionInUse
			}
			if got := bridgeserver.CodeOf(err); got != wantCode {
				return fail("send 错误码应为 %s，实际为 %s", wantCode, got)
			}
			if _, ok := h.sm.ActiveTurn(errPropSession); ok {
				return fail("被拒的 prompt 不应留下 Active_Turn")
			}
		} else {
			if err != nil || !receipt.Accepted {
				return fail("受理之后出错时 send 应成功，实际为 %+v、%v", receipt, err)
			}
			ev, werr := h.a.WaitForRun(h.reqCtx(), h.native(errPropSession), receipt.NativeMessageID)
			if werr != nil {
				return fail("WaitForRun 应返回终态事件，实际错误 %v", werr)
			}
			if ev.Type != eventRunFailed || ev.Status != statusFailed {
				return fail("终态应为 run.failed/failed，实际为 %s/%s", ev.Type, ev.Status)
			}
			summary = ev.Summary
		}

		switch kind {
		case errPropHeld:
			if c.BeforeAck {
				if summary != c.holderText() {
					return fail("会话占用的提示应为 %q，实际为 %q", c.holderText(), summary)
				}
				if !errPropIsHeld(err) {
					return fail("错误链上应保留 *kiro.SessionHeldElsewhereError")
				}
			} else if !strings.Contains(summary, "其他 Kiro 客户端") {
				return fail("受理之后的会话占用错误应使用会话占用提示，实际为 %q", summary)
			}
			if strings.Contains(summary, "700") || strings.Contains(summary, "pid") {
				return fail("提示不应含 pid：%q", summary)
			}
		case errPropUsed:
			if summary != errPropUsage {
				return fail("额度用尽的提示应为 %q，实际为 %q", errPropUsage, summary)
			}
		case errPropAuth:
			if c.BeforeAck && summary != errPropLogin || !strings.Contains(summary, "kiro-cli login") {
				return fail("需要认证的提示应为 %q，实际为 %q", errPropLogin, summary)
			}
		default:
			if !errPropHasHan(summary) || (c.BeforeAck && !strings.HasPrefix(summary, "发送消息失败：")) {
				return fail("其他错误应返回中文原因（发送消息失败：…），实际为 %q", summary)
			}
			for _, banned := range []string{"kiro-cli login", errPropUsage} {
				if strings.Contains(summary, banned) {
					return fail("其他错误不应使用 %q 的提示：%q", banned, summary)
				}
			}
		}
		if strings.Contains(summary, errPropUser) {
			return fail("外发文本含本机用户名，未脱敏：%q", summary)
		}

		// 诊断：只有需要认证的错误使诊断变为 needs_configuration；其余（含额度用尽）诊断的 state 与 Available 不变。
		rep := errPropDiagnose(h)
		if kind == errPropAuth {
			if rep.Available || rep.Diagnostic.State != kiro.DiagStateNeedsConfiguration || !strings.Contains(rep.Diagnostic.Summary, "kiro-cli login") {
				return fail("需要认证时诊断应为 needs_configuration 并提示 kiro-cli login，实际为 %+v", rep)
			}
		} else if !rep.Available || rep.Diagnostic.State != kiro.DiagStateReady {
			return fail("%s 错误不应改变诊断，实际为 %+v", kind, rep)
		}

		// 会话占用：每次 session/load 都恰好对应一次 session/close，Turn 结束后会话不再打开。
		h.waitReleased(errPropSession)
		log := h.log()
		if loads, closes := log.Count(kiro.MethodSessionLoad), log.Count(kiro.MethodSessionClose); loads != 1 || closes != 1 {
			return fail("应加载一次、关闭一次会话，实际 session/load %d 次、session/close %d 次", loads, closes)
		}
		return true
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 100, Rand: rand.New(rand.NewSource(38))}); err != nil {
		t.Fatal(err)
	}
}

func errPropIsHeld(err error) bool {
	var held *kiro.SessionHeldElsewhereError
	return errors.As(err, &held)
}

func errPropHasHan(s string) bool {
	for _, r := range s {
		if r >= 0x4e00 && r <= 0x9fff {
			return true
		}
	}
	return false
}
