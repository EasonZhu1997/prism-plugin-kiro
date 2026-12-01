package kiro

import (
	"errors"
	"io"
	"io/fs"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// 诊断映射的单元测试。家目录与路径都是合成值，用户名统一为 alice；家目录取 D:\home-dirs\alice 这种不在
// redact 通用规则（C:\Users\<名称> 等）之内的写法，用来确认是 Diagnose 自己的脱敏把它替换成了 ~。

const diagTestHome = `D:\home-dirs\alice`

// diagTestRedactor 是以合成家目录为用户目录的脱敏器。
func diagTestRedactor() *redact.Redactor { return redact.New(diagTestHome) }

// diagTestAllCaps 是声明了全部必需能力的 Initialize_Result。
var diagTestAllCaps = RequiredCapabilities{LoadSession: true, SessionList: true, SessionClose: true}

// diagTestReady 返回 ready 的输入：已初始化、能力齐全、最近一次 session/list 成功。
func diagTestReady() DiagnosticInput {
	return DiagnosticInput{Version: "3.7.0", Phase: ProcessInitialized, Capabilities: diagTestAllCaps, SessionListOK: true}
}

// diagTestLocateErr 用注入了合成环境变量的 Locator 产生一次定位错误。Locator 的脱敏器不知道合成家目录，
// 错误说明里因此保留完整路径，由 Diagnose 负责脱敏。
func diagTestLocateErr(t *testing.T, env map[string]string) error {
	t.Helper()
	loc := NewLocator(LocatorConfig{
		GOOS:   "windows",
		Getenv: func(k string) string { return env[k] },
		Stat: func(p string) (fs.FileInfo, error) {
			return nil, &fs.PathError{Op: "stat", Path: p, Err: fs.ErrNotExist}
		},
		Redactor: redact.New(),
		Logger:   redact.NewLogger(io.Discard, redact.New()),
	})
	_, err := loc.Locate()
	if err == nil {
		t.Fatal("Locate 应失败")
	}
	return err
}

// diagTestHasHan 报告 s 是否含有汉字。
func diagTestHasHan(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Han, r) })
}

// diagTestCheck 断言每个诊断都满足的字段不变量（需求 7.6、7.7、7.8、7.9、20.4）：component、facts 的四个键、
// 非 ready 时的中文 summary 与 detail、含 recheck 的 actions、UnavailableReason 等于 summary，以及文字中没有
// 合成用户名。
func diagTestCheck(t *testing.T, rep DiagnosticReport) {
	t.Helper()
	d := rep.Diagnostic
	if d.Component != "Kiro CLI" {
		t.Errorf("component = %q，期望 Kiro CLI", d.Component)
	}
	keys := make([]string, 0, len(d.Facts))
	for k := range d.Facts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"installed", "running", "transport", "transport_reachable"}; !slices.Equal(keys, want) {
		t.Errorf("facts 的键 = %v，期望 %v", keys, want)
	}
	for _, k := range []string{"installed", "running", "transport_reachable"} {
		if _, ok := d.Facts[k].(bool); !ok {
			t.Errorf("facts.%s = %#v，期望布尔值", k, d.Facts[k])
		}
	}
	if d.Facts["transport"] != "acp" {
		t.Errorf("facts.transport = %#v，期望 acp", d.Facts["transport"])
	}
	if d.State == DiagStateReady {
		if !rep.Available || rep.UnavailableReason != "" || len(d.Actions) != 0 {
			t.Errorf("ready 时应 Available=true、UnavailableReason 为空、没有 actions：%+v", rep)
		}
	} else {
		if rep.Available {
			t.Errorf("state %s 时 Available 应为 false", d.State)
		}
		if !diagTestHasHan(d.Summary) || !diagTestHasHan(d.Detail) {
			t.Errorf("state %s 应有中文 summary 与 detail：%q / %q", d.State, d.Summary, d.Detail)
		}
		if !slices.Contains(d.Actions, DiagActionRecheck) {
			t.Errorf("state %s 的 actions %v 应含 recheck", d.State, d.Actions)
		}
		if rep.UnavailableReason != d.Summary {
			t.Errorf("UnavailableReason = %q，应等于 summary %q", rep.UnavailableReason, d.Summary)
		}
	}
	for what, s := range map[string]string{"summary": d.Summary, "detail": d.Detail, "UnavailableReason": rep.UnavailableReason} {
		if strings.Contains(strings.ToLower(s), "alice") {
			t.Errorf("%s 含完整的用户目录路径：%q", what, s)
		}
	}
}

// diagTestFacts 断言 facts 的三个布尔值。
func diagTestFacts(t *testing.T, rep DiagnosticReport, installed, running, reachable bool) {
	t.Helper()
	f := rep.Diagnostic.Facts
	if f["installed"] != installed || f["running"] != running || f["transport_reachable"] != reachable {
		t.Errorf("facts = %v，期望 installed=%v running=%v transport_reachable=%v", f, installed, running, reachable)
	}
}

// 覆盖：需求 7.2、7.3、7.4、7.5、7.6、7.7、7.8、7.9、3.3、3.4、4.5、4.6、4.10（逐行覆盖设计 Diagnostics Mapping
// 的诊断表：state、code、actions 与 facts；找到 kiro-cli 时 actual_version 为 --version 报告的版本）
func TestDiagnoseMappingTable(t *testing.T) {
	missingClose := diagTestAllCaps
	missingClose.SessionClose = false
	cases := []struct {
		name                          string
		in                            DiagnosticInput
		state, code                   string
		actions                       []string
		installed, running, reachable bool
		version                       string
		summaryHas, detailHas         []string
	}{
		{
			name:  "正在启动、未得 Initialize_Result",
			in:    DiagnosticInput{Version: "3.7.0", Phase: ProcessStarting},
			state: DiagStateConnecting, code: DiagCodeRuntimeConnecting, actions: []string{"recheck"},
			installed: true, running: true, version: "3.7.0",
			detailHas: []string{"--agent-engine=v3"},
		},
		{
			name: "覆盖变量无效",
			in: DiagnosticInput{Version: "3.7.0", LocateErr: diagTestLocateErr(t, map[string]string{
				EnvKiroCLI: diagTestHome + `\tools\kiro-cli.exe`,
			})},
			state: DiagStateNotInstalled, code: DiagCodeLocationInvalid, actions: []string{"locate_agent", "recheck"},
			summaryHas: []string{EnvKiroCLI},
			detailHas:  []string{EnvKiroCLI, `~\tools\kiro-cli.exe`},
		},
		{
			name:  "全部找不到",
			in:    DiagnosticInput{LocateErr: diagTestLocateErr(t, map[string]string{"PATH": `C:\Windows`})},
			state: DiagStateNotInstalled, code: DiagCodeProgramNotFound, actions: []string{"open_download", "recheck"},
			detailHas: []string{KiroCLIInstallDocsURL, EnvKiroCLI, `%LOCALAPPDATA%\Kiro-Cli\kiro-cli.exe`},
		},
		{
			name: "需要认证",
			in: func() DiagnosticInput {
				in := diagTestReady()
				in.AuthRequired = true
				return in
			}(),
			state: DiagStateNeedsConfiguration, code: DiagCodeAuthRequired, actions: []string{"recheck"},
			installed: true, running: true, reachable: true, version: "3.7.0",
			summaryHas: []string{"kiro-cli login"}, detailHas: []string{"kiro-cli login"},
		},
		{
			name:  "缺少会话关闭能力",
			in:    DiagnosticInput{Version: "3.7.0", Phase: ProcessInitialized, Capabilities: missingClose},
			state: DiagStateIncompatible, code: DiagCodeCapabilityMissing, actions: []string{"recheck"},
			installed: true, running: true, reachable: true, version: "3.7.0",
			summaryHas: []string{"sessionCapabilities.close"}, detailHas: []string{"kiro-cli update", "3.7.0"},
		},
		{
			name:  "拒绝 --agent-engine=v3",
			in:    DiagnosticInput{Version: "2.9.1", StartFailures: 1, LastStartFailure: StartFailureEngineRejected},
			state: DiagStateIncompatible, code: DiagCodeEngineUnsupported, actions: []string{"recheck"},
			installed: true, version: "2.9.1",
			summaryHas: []string{"V3"}, detailHas: []string{"--agent-engine=v3", "kiro-cli update"},
		},
		{
			name:  "30 秒未初始化",
			in:    DiagnosticInput{Version: "3.7.0", StartFailures: 1, LastStartFailure: StartFailureInitTimeout},
			state: DiagStateUnavailable, code: DiagCodeRuntimeUnavailable, actions: []string{"recheck"},
			installed: true, version: "3.7.0",
			summaryHas: []string{"30 秒"},
		},
		{
			name: "连续 5 次启动失败",
			in: DiagnosticInput{Version: "3.7.0", StartFailures: 5, LastStartFailure: StartFailureExited,
				StartFailureDetail: "退出码 1", RestartStopped: true},
			state: DiagStateUnavailable, code: DiagCodeRuntimeUnavailable, actions: []string{"recheck"},
			installed: true, version: "3.7.0",
			summaryHas: []string{"5 次", "停止自动重启"}, detailHas: []string{"退出码 1"},
		},
		{
			name:  "已 initialize 且最近 session/list 成功",
			in:    diagTestReady(),
			state: DiagStateReady, code: DiagCodeReady,
			installed: true, running: true, reachable: true, version: "3.7.0",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rep := Diagnose(c.in, diagTestRedactor())
			diagTestCheck(t, rep)
			d := rep.Diagnostic
			if d.State != c.state || d.Code != c.code {
				t.Fatalf("state/code = %s/%s，期望 %s/%s（%q）", d.State, d.Code, c.state, c.code, d.Summary)
			}
			if !slices.Equal(d.Actions, c.actions) {
				t.Errorf("actions = %v，期望 %v", d.Actions, c.actions)
			}
			diagTestFacts(t, rep, c.installed, c.running, c.reachable)
			if d.ActualVersion != c.version {
				t.Errorf("actual_version = %q，期望 %q", d.ActualVersion, c.version)
			}
			if rep.Available != (c.state == DiagStateReady) {
				t.Errorf("Available = %v", rep.Available)
			}
			for _, s := range c.summaryHas {
				if !strings.Contains(d.Summary, s) {
					t.Errorf("summary 应含 %q：%q", s, d.Summary)
				}
			}
			for _, s := range c.detailHas {
				if !strings.Contains(d.Detail, s) {
					t.Errorf("detail 应含 %q：%q", s, d.Detail)
				}
			}
		})
	}
}

// 覆盖：需求 7.4（缺少 loadSession、会话列表或会话关闭能力时为 incompatible，summary 逐一指出缺少的能力，
// actual_version 为 Kiro CLI 版本；缺少能力优先于需要认证）
func TestDiagnoseMissingCapabilities(t *testing.T) {
	cases := []struct {
		name string
		caps RequiredCapabilities
		want []string
	}{
		{"loadSession", RequiredCapabilities{SessionList: true, SessionClose: true}, []string{"loadSession"}},
		{"会话列表", RequiredCapabilities{LoadSession: true, SessionClose: true}, []string{"sessionCapabilities.list"}},
		{"会话关闭", RequiredCapabilities{LoadSession: true, SessionList: true}, []string{"sessionCapabilities.close"}},
		{"全部缺少", RequiredCapabilities{}, []string{"loadSession", "sessionCapabilities.list", "sessionCapabilities.close"}},
	}
	all := []string{"loadSession", "sessionCapabilities.list", "sessionCapabilities.close"}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := DiagnosticInput{Version: "3.7.0", Phase: ProcessInitialized, Capabilities: c.caps, AuthRequired: true, SessionListOK: true}
			rep := Diagnose(in, diagTestRedactor())
			diagTestCheck(t, rep)
			d := rep.Diagnostic
			if d.State != DiagStateIncompatible || d.Code != DiagCodeCapabilityMissing || d.ActualVersion != "3.7.0" {
				t.Fatalf("诊断 = %s/%s（%q），actual_version %q", d.State, d.Code, d.Summary, d.ActualVersion)
			}
			for _, name := range all {
				if got, want := strings.Contains(d.Summary, name), slices.Contains(c.want, name); got != want {
					t.Errorf("summary 是否含 %s：%v，期望 %v：%q", name, got, want, d.Summary)
				}
			}
		})
	}
}

// 覆盖：需求 7.2、7.3、4.9（表外的过渡情形：尚未启动与等待重启时为 connecting；已初始化而还没有
// session/list 的结果时为 connecting；session/list 失败时为 unavailable 并给出脱敏后的原因）
func TestDiagnoseTransitionalStates(t *testing.T) {
	t.Run("尚未启动", func(t *testing.T) {
		rep := Diagnose(DiagnosticInput{Version: "3.7.0"}, diagTestRedactor())
		diagTestCheck(t, rep)
		if d := rep.Diagnostic; d.State != DiagStateConnecting || d.Code != DiagCodeRuntimeConnecting {
			t.Fatalf("诊断 = %s/%s", d.State, d.Code)
		}
		diagTestFacts(t, rep, true, false, false)
	})
	t.Run("启动失败后等待重试", func(t *testing.T) {
		in := DiagnosticInput{Version: "3.7.0", Phase: ProcessIdle, StartFailures: 2, LastStartFailure: StartFailureExited,
			StartFailureDetail: "退出码 1：无法打开 " + diagTestHome + `\.kiro\logs\kiro.log` + "\n第二行"}
		rep := Diagnose(in, diagTestRedactor())
		diagTestCheck(t, rep)
		d := rep.Diagnostic
		if d.State != DiagStateConnecting || !strings.Contains(d.Summary, "重试") {
			t.Fatalf("诊断 = %s（%q）", d.State, d.Summary)
		}
		for _, s := range []string{"2 次", "退出码 1", `~\.kiro\logs\kiro.log`} {
			if !strings.Contains(d.Detail, s) {
				t.Errorf("detail 应含 %q：%q", s, d.Detail)
			}
		}
		if strings.Contains(d.Detail, "\n") {
			t.Errorf("嵌入的说明应是单行：%q", d.Detail)
		}
		diagTestFacts(t, rep, true, false, false)
	})
	t.Run("已初始化、等待 session/list", func(t *testing.T) {
		rep := Diagnose(DiagnosticInput{Version: "3.7.0", Phase: ProcessInitialized, Capabilities: diagTestAllCaps}, diagTestRedactor())
		diagTestCheck(t, rep)
		if d := rep.Diagnostic; d.State != DiagStateConnecting {
			t.Fatalf("诊断 = %s", d.State)
		}
		diagTestFacts(t, rep, true, true, true)
	})
	t.Run("session/list 失败", func(t *testing.T) {
		in := DiagnosticInput{Version: "3.7.0", Phase: ProcessInitialized, Capabilities: diagTestAllCaps,
			SessionListError: "Kiro CLI 对 session/list 返回错误 -32603：cannot read " + diagTestHome + `\.kiro\sessions`}
		rep := Diagnose(in, diagTestRedactor())
		diagTestCheck(t, rep)
		d := rep.Diagnostic
		if d.State != DiagStateUnavailable || d.Code != DiagCodeRuntimeUnavailable {
			t.Fatalf("诊断 = %s/%s", d.State, d.Code)
		}
		if !strings.Contains(d.Detail, `-32603`) || !strings.Contains(d.Detail, `~\.kiro\sessions`) {
			t.Errorf("detail 应含脱敏后的原因：%q", d.Detail)
		}
		diagTestFacts(t, rep, true, true, true)
	})
	t.Run("超长的原因被截断", func(t *testing.T) {
		in := DiagnosticInput{Phase: ProcessInitialized, Capabilities: diagTestAllCaps, SessionListError: strings.Repeat("错", 5000)}
		d := Diagnose(in, diagTestRedactor()).Diagnostic
		if n := strings.Count(d.Detail, "错"); n >= diagFragmentRunes || !strings.Contains(d.Detail, "…") {
			t.Errorf("嵌入的原因应截断到 %d 个字符以内：含 %d 个", diagFragmentRunes, n)
		}
	})
}

// 覆盖：需求 7.2、7.4、7.5、4.10（多个条件同时成立时的优先级：运行中的进程以它为准，不看过期的定位错误；
// 正在启动时为 connecting；拒绝 V3 优先于停止自动重启；停止自动重启时 summary 给出失败次数）
func TestDiagnosePrecedence(t *testing.T) {
	notFound := diagTestLocateErr(t, nil)
	cases := []struct {
		name, state, code string
		in                DiagnosticInput
		summaryHas        string
	}{
		{"运行中的进程不看定位错误", DiagStateReady, DiagCodeReady,
			func() DiagnosticInput { in := diagTestReady(); in.LocateErr = notFound; return in }(), ""},
		{"定位错误优先于启动失败", DiagStateNotInstalled, DiagCodeProgramNotFound,
			DiagnosticInput{LocateErr: notFound, StartFailures: 5, RestartStopped: true, LastStartFailure: StartFailureExited}, ""},
		{"重新启动中为 connecting", DiagStateConnecting, DiagCodeRuntimeConnecting,
			DiagnosticInput{Phase: ProcessStarting, StartFailures: 5, RestartStopped: true, LastStartFailure: StartFailureInitTimeout}, ""},
		{"拒绝 V3 优先于停止自动重启", DiagStateIncompatible, DiagCodeEngineUnsupported,
			DiagnosticInput{StartFailures: 5, RestartStopped: true, LastStartFailure: StartFailureEngineRejected}, ""},
		{"停止自动重启优先于超时", DiagStateUnavailable, DiagCodeRuntimeUnavailable,
			DiagnosticInput{StartFailures: 6, RestartStopped: true, LastStartFailure: StartFailureInitTimeout}, "6 次"},
		{"需要认证时进程未运行按启动状态", DiagStateConnecting, DiagCodeRuntimeConnecting,
			DiagnosticInput{Phase: ProcessStarting, AuthRequired: true}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rep := Diagnose(c.in, diagTestRedactor())
			diagTestCheck(t, rep)
			if d := rep.Diagnostic; d.State != c.state || d.Code != c.code || !strings.Contains(d.Summary, c.summaryHas) {
				t.Fatalf("诊断 = %s/%s（%q），期望 %s/%s 且 summary 含 %q", d.State, d.Code, d.Summary, c.state, c.code, c.summaryHas)
			}
		})
	}
}

// 覆盖：需求 3.3、20.4（location_invalid 的 detail 指出 PRISM_KIRO_CLI，路径中的家目录替换为 ~；定位、启动失败
// 与 session/list 的说明经 Diagnose 自己的脱敏器处理，不依赖来源是否已脱敏；不是版本号形状的 Version 被忽略）
func TestDiagnoseRedaction(t *testing.T) {
	invalid := diagTestLocateErr(t, map[string]string{EnvKiroCLI: diagTestHome + `\AppData\Local\Kiro-Cli\kiro.exe`})
	if !strings.Contains(invalid.Error(), "alice") {
		t.Fatalf("前提：Locator 的说明应保留完整路径，由 Diagnose 脱敏：%q", invalid.Error())
	}
	inputs := map[string]DiagnosticInput{
		"location_invalid": {LocateErr: invalid},
		"其他定位错误":           {LocateErr: errors.New("无法访问 " + diagTestHome + `\bin`)},
		"engine_unsupported": {LastStartFailure: StartFailureEngineRejected,
			StartFailureDetail: "error: unexpected argument '--agent-engine' found (" + diagTestHome + `\bin\kiro-cli.exe)`},
		"runtime_unavailable": {RestartStopped: true, StartFailures: 5, LastStartFailure: StartFailureExited,
			StartFailureDetail: "Error: cannot open /home/alice/.kiro/settings.json"},
		"session/list 失败": {Phase: ProcessInitialized, Capabilities: diagTestAllCaps, SessionListError: diagTestHome + `\.kiro is locked`},
	}
	for name, in := range inputs {
		t.Run(name, func(t *testing.T) {
			rep := Diagnose(in, redact.New(diagTestHome, "/home/alice"))
			diagTestCheck(t, rep)
			if !strings.Contains(rep.Diagnostic.Detail, "~") {
				t.Errorf("detail 中的家目录应替换为 ~：%q", rep.Diagnostic.Detail)
			}
		})
	}
	if d := Diagnose(DiagnosticInput{LocateErr: invalid}, diagTestRedactor()).Diagnostic; !strings.Contains(d.Detail, EnvKiroCLI) ||
		!strings.Contains(d.Detail, `~\AppData\Local\Kiro-Cli\kiro.exe`) {
		t.Errorf("location_invalid 的 detail 应指出 %s 与脱敏后的路径：%q", EnvKiroCLI, d.Detail)
	}

	in := diagTestReady()
	in.Version = diagTestHome + `\kiro-cli.exe 3.7.0`
	if d := Diagnose(in, diagTestRedactor()).Diagnostic; d.ActualVersion != "" || strings.Contains(d.Detail, "alice") {
		t.Errorf("不是版本号的 Version 应被忽略：actual_version %q，detail %q", d.ActualVersion, d.Detail)
	}
	in.Version = " 3.8.0-beta.1 "
	if d := Diagnose(in, nil).Diagnostic; d.ActualVersion != "3.8.0-beta.1" {
		t.Errorf("actual_version = %q，期望 3.8.0-beta.1", d.ActualVersion)
	}
}

// 覆盖：需求 7.13、4.6、7.3（额度用尽 UsageLimitReachedError 不改变诊断：ready 时仍为 ready、Available 仍为
// true；其他错误同样不变；需要认证的错误转为 needs_configuration，之后 session/list 成功即恢复为 ready；
// 不是认证的 session/list 失败转为 unavailable）
func TestDiagnoseRequestErrors(t *testing.T) {
	red := diagTestRedactor()
	in := diagTestReady()
	ready := Diagnose(in, red)
	if !ready.Available || ready.Diagnostic.State != DiagStateReady {
		t.Fatalf("前提：应为 ready：%+v", ready)
	}

	in.NoteRequestError(RequestErrorUsageLimit)
	in.NoteSessionList(errors.New("You've reached your monthly usage limit."), RequestErrorUsageLimit)
	in.NoteRequestError(RequestErrorOther)
	in.NoteRequestError("")
	if got := Diagnose(in, red); !reflect.DeepEqual(got, ready) {
		t.Fatalf("额度用尽与其他错误不应改变诊断：\n得到 %+v\n期望 %+v", got, ready)
	}

	// 额度用尽也不改变非 ready 的诊断。
	busy := DiagnosticInput{Version: "3.7.0", Phase: ProcessStarting}
	before := Diagnose(busy, red)
	busy.NoteRequestError(RequestErrorUsageLimit)
	if got := Diagnose(busy, red); !reflect.DeepEqual(got, before) {
		t.Fatalf("额度用尽不应改变 connecting 的诊断：%+v", got)
	}

	in.NoteRequestError(RequestErrorAuth)
	rep := Diagnose(in, red)
	diagTestCheck(t, rep)
	if rep.Available || rep.Diagnostic.State != DiagStateNeedsConfiguration || rep.Diagnostic.Code != DiagCodeAuthRequired {
		t.Fatalf("需要认证时应为 needs_configuration：%+v", rep)
	}
	in.NoteRequestError(RequestErrorUsageLimit) // 认证问题未解决前，额度错误不会让诊断回到 ready
	if got := Diagnose(in, red); got.Diagnostic.State != DiagStateNeedsConfiguration {
		t.Fatalf("额度错误不应清除认证状态：%s", got.Diagnostic.State)
	}

	in.NoteSessionList(nil, "") // 用户登录后重新检查，后台 session/list 成功
	if got := Diagnose(in, red); !reflect.DeepEqual(got, ready) {
		t.Fatalf("session/list 成功后应恢复为 ready：%+v", got)
	}

	in.NoteSessionList(errors.New("Sign in to Kiro to send a prompt."), RequestErrorAuth)
	if got := Diagnose(in, red); got.Diagnostic.State != DiagStateNeedsConfiguration {
		t.Fatalf("session/list 返回认证错误时应为 needs_configuration：%s", got.Diagnostic.State)
	}
	in.NoteSessionList(nil, "")
	in.NoteSessionList(errors.New("Kiro CLI 对 session/list 返回错误 -32603：Internal error"), RequestErrorOther)
	rep = Diagnose(in, red)
	diagTestCheck(t, rep)
	if rep.Diagnostic.State != DiagStateUnavailable || !strings.Contains(rep.Diagnostic.Detail, "Internal error") {
		t.Fatalf("session/list 失败时应为 unavailable 并给出原因：%+v", rep.Diagnostic)
	}
	in.NoteSessionList(errors.New(""), RequestErrorOther)
	if rep := Diagnose(in, red); rep.Diagnostic.State != DiagStateUnavailable {
		t.Fatalf("没有说明的 session/list 错误也应为 unavailable：%s", rep.Diagnostic.State)
	}
}

// 覆盖：需求 7.9、7.8（每次调用返回新的 actions 与 facts，调用方修改不影响之后的诊断）
func TestDiagnoseReturnsFreshSlices(t *testing.T) {
	in := DiagnosticInput{LocateErr: diagTestLocateErr(t, nil)}
	first := Diagnose(in, nil)
	first.Diagnostic.Actions[0] = "changed"
	first.Diagnostic.Facts["installed"] = true
	second := Diagnose(in, nil)
	if second.Diagnostic.Actions[0] != DiagActionOpenDownload || second.Diagnostic.Facts["installed"] != false {
		t.Fatalf("修改上一次的结果影响了新的诊断：%+v", second.Diagnostic)
	}
}
