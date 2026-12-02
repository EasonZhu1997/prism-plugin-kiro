// Feature: prism-plugin-kiro, Property 9: 诊断字段不变量
// 覆盖：需求 7.3、7.4、7.6、7.7、7.8、7.9

package kiro

import (
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/quick"
	"unicode"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// 合成家目录，用户名 zqdiag 不会出现在任何固定文案中。
const diagPropHome = `D:\home-dirs\zqdiag`

// diagPropCase 是随机的运行状态与 CLI 版本。
type diagPropCase struct {
	In DiagnosticInput
}

func diagPropHasHan(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Han, r) })
}

// Generate 实现 quick.Generator：随机的进程阶段、定位错误、版本、能力、启动失败与最近一次 session/list 结果。
func (diagPropCase) Generate(rng *rand.Rand, _ int) reflect.Value {
	versions := []string{"", "3.7.0", "3.6.1", "10.0.2-beta.1", "v?", "not a version", strings.Repeat("9", 80), "  3.7.0 "}
	details := []string{"", "退出码 1", diagPropHome + `\.kiro\logs\a.log: 权限被拒绝`, "line1\nline2\x1b[31m红\x1b[0m", strings.Repeat("长说明", 200), "bearer token=abc123def456ghi789jkl0"}
	in := DiagnosticInput{
		Version:            versions[rng.Intn(len(versions))],
		Phase:              []ProcessPhase{"", ProcessIdle, ProcessStarting, ProcessInitialized, ProcessInitialized}[rng.Intn(5)],
		Capabilities:       RequiredCapabilities{LoadSession: rng.Intn(3) != 0, SessionList: rng.Intn(3) != 0, SessionClose: rng.Intn(3) != 0},
		StartFailures:      rng.Intn(8),
		LastStartFailure:   []StartFailure{StartFailureNone, StartFailureEngineRejected, StartFailureInitTimeout, StartFailureExited}[rng.Intn(4)],
		StartFailureDetail: details[rng.Intn(len(details))],
		RestartStopped:     rng.Intn(4) == 0,
		AuthRequired:       rng.Intn(4) == 0,
		SessionListOK:      rng.Intn(2) == 0,
	}
	if rng.Intn(3) == 0 {
		in.SessionListError = details[rng.Intn(len(details))]
	}
	switch rng.Intn(4) {
	case 0:
		in.LocateErr = &LocateError{Code: LocateLocationInvalid, msg: "PRISM_KIRO_CLI 指向的 " + diagPropHome + `\bin\kiro-cli.exe 不存在`}
	case 1:
		in.LocateErr = &LocateError{Code: LocateProgramNotFound, msg: "在 PATH 与 " + diagPropHome + `\.local\bin 中都没有找到 kiro-cli`}
	case 2:
		in.LocateErr = errors.New("其他类型的定位错误 " + diagPropHome)
	}
	// 进一步随机地经 Note 方法改变输入，覆盖 session/list 与请求错误的记录路径。
	for i, n := 0, rng.Intn(3); i < n; i++ {
		kind := []RequestErrorKind{RequestErrorOther, RequestErrorAuth, RequestErrorUsageLimit}[rng.Intn(3)]
		if rng.Intn(2) == 0 {
			in.NoteRequestError(kind)
		} else if rng.Intn(2) == 0 {
			in.NoteSessionList(nil, kind)
		} else {
			in.NoteSessionList(fmt.Errorf("session/list 失败 %s", details[rng.Intn(len(details))]), kind)
		}
	}
	return reflect.ValueOf(diagPropCase{In: in})
}

// 对任意诊断状态：component 恒为 Kiro CLI；facts 恒含 installed、running、transport、transport_reachable；
// actual_version 只在找到 kiro-cli 且版本合法时为 --version 报告的版本；非 ready 状态有中文 summary 与 detail、
// actions 含 recheck，且 Available=false 时 UnavailableReason 等于 summary；文字中没有完整的用户目录路径。
func TestPropDiagnosticInvariants(t *testing.T) {
	r := redact.New(diagPropHome)
	prop := func(c diagPropCase) bool {
		rep := Diagnose(c.In, r)
		d := rep.Diagnostic
		fail := func(format string, args ...any) bool {
			t.Logf("输入 %+v\n报告 %+v\n"+format, append([]any{c.In, rep}, args...)...)
			return false
		}
		if d.Component != "Kiro CLI" {
			return fail("component = %q", d.Component)
		}
		keys := make([]string, 0, len(d.Facts))
		for k := range d.Facts {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if !slices.Equal(keys, []string{"installed", "running", "transport", "transport_reachable"}) {
			return fail("facts 的键 = %v", keys)
		}
		for _, k := range []string{"installed", "running", "transport_reachable"} {
			if _, ok := d.Facts[k].(bool); !ok {
				return fail("facts.%s 不是布尔值", k)
			}
		}
		if d.Facts["transport"] != DiagnosticTransport {
			return fail("facts.transport = %v", d.Facts["transport"])
		}
		// actual_version：只有找到 kiro-cli（installed）且版本合法时才有，值为去掉空白的版本号。
		wantVersion := ""
		if v := strings.TrimSpace(c.In.Version); d.Facts["installed"] == true && versionValid(v) {
			wantVersion = v
		}
		if d.ActualVersion != wantVersion {
			return fail("actual_version = %q，期望 %q", d.ActualVersion, wantVersion)
		}
		if rep.Available != (d.State == DiagStateReady) {
			return fail("Available 应当且仅当 state 为 ready")
		}
		if d.State == DiagStateReady {
			if rep.UnavailableReason != "" {
				return fail("ready 时 UnavailableReason 应为空")
			}
		} else {
			if !diagPropHasHan(d.Summary) || !diagPropHasHan(d.Detail) {
				return fail("非 ready 状态应有中文 summary 与 detail")
			}
			if !slices.Contains(d.Actions, DiagActionRecheck) {
				return fail("actions %v 应含 recheck", d.Actions)
			}
			if rep.UnavailableReason != d.Summary {
				return fail("UnavailableReason 应等于 summary")
			}
		}
		for _, s := range []string{d.Summary, d.Detail, rep.UnavailableReason} {
			if strings.Contains(strings.ToLower(s), "zqdiag") || strings.Contains(s, "bearer token=abc123") {
				return fail("文字泄露了用户目录或令牌：%q", s)
			}
		}
		// 进程已初始化且缺少必需能力：incompatible，summary 指出缺少的每一项。
		if c.In.Phase == ProcessInitialized {
			if missing := c.In.Capabilities.missing(); len(missing) > 0 {
				if d.State != DiagStateIncompatible || d.Code != DiagCodeCapabilityMissing {
					return fail("缺少能力时应为 incompatible/capability_missing")
				}
				for _, m := range missing {
					if !strings.Contains(d.Summary, m) {
						return fail("summary 应指出缺少的能力 %q", m)
					}
				}
			}
		}
		return true
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 500, Rand: rand.New(rand.NewSource(9))}); err != nil {
		t.Fatal(err)
	}
}

// 对任意缺少 loadSession、会话列表或会话关闭能力的 Initialize_Result：诊断为 incompatible，summary 指出缺少的能力，
// 且与是否登录、session/list 结果与定位错误无关（进程在运行时以它为准）。
func TestPropDiagnosticMissingCapabilities(t *testing.T) {
	r := redact.New(diagPropHome)
	prop := func(c diagPropCase, loadSession, list, closeCap bool) bool {
		if loadSession && list && closeCap {
			return true // 能力齐全不在本属性之内
		}
		in := c.In
		in.Phase = ProcessInitialized
		in.Capabilities = RequiredCapabilities{LoadSession: loadSession, SessionList: list, SessionClose: closeCap}
		rep := Diagnose(in, r)
		d := rep.Diagnostic
		if d.State != DiagStateIncompatible || d.Code != DiagCodeCapabilityMissing || rep.Available {
			t.Logf("输入 %+v 的报告 %+v", in, rep)
			return false
		}
		for _, want := range []struct {
			missing bool
			name    string
		}{{!loadSession, "loadSession"}, {!list, "sessionCapabilities.list"}, {!closeCap, "sessionCapabilities.close"}} {
			if want.missing != strings.Contains(d.Summary, want.name) {
				t.Logf("summary %q 对 %s 的提及与缺失情况不符", d.Summary, want.name)
				return false
			}
		}
		return true
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 300, Rand: rand.New(rand.NewSource(10))}); err != nil {
		t.Fatal(err)
	}
}
