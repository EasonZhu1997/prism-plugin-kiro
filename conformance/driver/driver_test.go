package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// stubPackage 是自测用桩插件的包路径。
const stubPackage = "github.com/EasonZhu1997/prism-plugin-kiro/conformance/driver/stubplugin"

// 由 TestMain 构建的可执行文件；短测试模式下为空。
var (
	fakeCLIPath string
	stubPath    string
	buildErr    error
)

func TestMain(m *testing.M) {
	flag.Parse()
	code := func() int {
		dir, err := os.MkdirTemp("", "conformance-driver-test-")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer os.RemoveAll(dir)
		if !testing.Short() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			fakeCLIPath, buildErr = fakeacp.BuildCLI(ctx, dir)
			if buildErr == nil {
				stubPath, buildErr = buildStub(ctx, dir)
			}
			cancel()
		}
		return m.Run()
	}()
	os.Exit(code)
}

// buildStub 用 go build 把桩插件构建到 dir。
func buildStub(ctx context.Context, dir string) (string, error) {
	out := filepath.Join(dir, "stub-plugin")
	if runtime.GOOS == "windows" {
		out += ".exe"
	}
	goTool := "go"
	if root := os.Getenv("GOROOT"); root != "" {
		candidate := filepath.Join(root, "bin", "go")
		if runtime.GOOS == "windows" {
			candidate += ".exe"
		}
		if _, err := os.Stat(candidate); err == nil {
			goTool = candidate
		}
	}
	cmd := exec.CommandContext(ctx, goTool, "build", "-o", out, stubPackage)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("构建桩插件失败：%v\n%s", err, buf.String())
	}
	return out, nil
}

// requireBinaries 在短测试模式下跳过需要子进程的测试，构建失败时让测试失败。
func requireBinaries(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("短测试模式下跳过构建与运行子进程")
	}
	if buildErr != nil {
		t.Fatal(buildErr)
	}
}

// runDriver 在进程内运行驱动，返回退出码与输出。
func runDriver(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code := run(args, &out, &out)
	return code, out.String()
}

// 覆盖：需求 21.4（驱动经 stdio 依次验证 probe、discover、listSessions、openDraft、controlDraft、
// startDraftWithMessage、subscribe、waitForRun、readHistoryStream、controlSession（model.switch、reasoning.switch、
// plan.set、permission.switch 与 rename）、工具审批、interrupt、delete 与 close，并用 fake 记录确认只调用已公布方法、
// 会话都以 session/close 关闭；按设计行为实现的桩插件全部通过，退出码为 0）。
func TestDriverPassesAgainstStub(t *testing.T) {
	requireBinaries(t)
	t.Setenv("STUB_FAULT", "")
	code, out := runDriver(t, "-plugin", stubPath, "-fake-cli", fakeCLIPath, "-work-dir", filepath.Join(t.TempDir(), "work"), "-timeout", "4m")
	if code != exitPass || !strings.Contains(out, "一致性检查通过") {
		t.Fatalf("对按设计实现的桩插件，驱动应全部通过（退出码 %d）：\n%s", code, out)
	}
	for _, want := range []string{"adapter.probe", "readHistoryStream", "工具审批", "adapter.interrupt", "Fake 记录"} {
		if !strings.Contains(out, want) {
			t.Errorf("输出应包含步骤 %q：\n%s", want, out)
		}
	}
}

// 覆盖：需求 21.4、13.10（桩插件在 Turn 结束时不向订阅推送终态事件，驱动以非 0 退出码报告该步骤的中文原因）。
func TestDriverDetectsMissingTerminalEvent(t *testing.T) {
	requireBinaries(t)
	t.Setenv("STUB_FAULT", "drop_terminal_event")
	code, out := runDriver(t, "-plugin", stubPath, "-fake-cli", fakeCLIPath, "-work-dir", filepath.Join(t.TempDir(), "work"), "-timeout", "2m")
	if code != exitFail {
		t.Fatalf("少推终态事件时驱动应以退出码 %d 结束，实际 %d：\n%s", exitFail, code, out)
	}
	for _, want := range []string{"一致性检查失败：步骤 8", "订阅应收到该 Turn 的终态事件（需求 13.10）"} {
		if !strings.Contains(out, want) {
			t.Errorf("输出应包含 %q：\n%s", want, out)
		}
	}
}

// 覆盖：需求 21.4、9.6（桩插件在 Turn 结束后不关闭会话，驱动借助 fake 记录发现并以非 0 退出码报告）。
func TestDriverDetectsSessionLeftOpen(t *testing.T) {
	requireBinaries(t)
	t.Setenv("STUB_FAULT", "keep_session_open")
	code, out := runDriver(t, "-plugin", stubPath, "-fake-cli", fakeCLIPath, "-work-dir", filepath.Join(t.TempDir(), "work"), "-timeout", "2m")
	if code != exitFail {
		t.Fatalf("Turn 结束后不关闭会话时驱动应以退出码 %d 结束，实际 %d：\n%s", exitFail, code, out)
	}
	for _, want := range []string{"一致性检查失败：步骤 8", "没有以 session/close 关闭会话"} {
		if !strings.Contains(out, want) {
			t.Errorf("输出应包含 %q：\n%s", want, out)
		}
	}
}

// 覆盖：需求 21.4、13.4（设计决定 D13：桩插件把只刷新目录或详情的事件推送成既无 text 又无 run_id 的 session.updated，
// 驱动的全程检查发现它，以非 0 退出码报告中文原因）。
func TestDriverDetectsBareSessionUpdated(t *testing.T) {
	requireBinaries(t)
	t.Setenv("STUB_FAULT", "bare_session_updated")
	code, out := runDriver(t, "-plugin", stubPath, "-fake-cli", fakeCLIPath, "-work-dir", filepath.Join(t.TempDir(), "work"), "-timeout", "2m")
	if code != exitFail {
		t.Fatalf("刷新事件为只带 summary 的 session.updated 时驱动应以退出码 %d 结束，实际 %d：\n%s", exitFail, code, out)
	}
	for _, want := range []string{"一致性检查失败", "协议违规：插件推送了既无 text 又无 run_id 的 session.updated"} {
		if !strings.Contains(out, want) {
			t.Errorf("输出应包含 %q：\n%s", want, out)
		}
	}
}

// 覆盖：需求 21.4（参数错误或插件不可用时以退出码 2 结束，并输出中文原因）。
func TestUsageErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-plugin.exe")
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"缺少插件路径", nil, "缺少 -plugin"},
		{"插件不存在", []string{"-plugin", missing}, "插件可执行文件不可用"},
		{"位置参数", []string{"-plugin", missing, "extra"}, "不接受位置参数"},
		{"时限无效", []string{"-plugin", missing, "-timeout", "0s"}, "-timeout 必须大于 0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out := runDriver(t, tc.args...)
			if code != exitUsage || !strings.Contains(out, tc.want) {
				t.Errorf("退出码 = %d，输出 = %q；应为 %d 且包含 %q", code, out, exitUsage, tc.want)
			}
		})
	}
}

// 覆盖：需求 21.4（内嵌的场景能被 Fake_ACP_Agent 解析，并含驱动依赖的会话、标签与推理强度目录）。
func TestEmbeddedScenario(t *testing.T) {
	sc, err := fakeacp.ParseScenario(scenarioJSON)
	if err != nil {
		t.Fatal(err)
	}
	d := &driver{sc: sc}
	if spec := d.spec(sessHistory); len(spec.Turns) <= 20 {
		t.Errorf("历史会话应有超过 20 个 Turn，才能验证 N 的上限与翻页，实际 %d 个", len(spec.Turns))
	}
	for _, tag := range []string{tagDraftA, tagDraftB, tagApproval, tagLong, tagBurst} {
		if d.ruleReply(tag) == "" && tag != tagLong {
			t.Errorf("标签 %s 的规则应有回复", tag)
		}
	}
	// 突发的 Turn：300 个片段，每个片段一个字符，回复不超过 600 个字符，终态之前的最后一条回复进度应恰为完整回复（D15）。
	if n, reply := d.ruleChunks(tagBurst), d.ruleReply(tagBurst); n != 300 || len([]rune(reply)) != n {
		t.Errorf("标签 %s 的规则应有 300 个单字符片段，实际 %d 个片段、%d 个字符", tagBurst, n, len([]rune(reply)))
	}
	if levels := d.effortLevels(modelDefault); len(levels) == 0 || len(d.effortLevels(modelOther)) == 0 {
		t.Errorf("默认模型与切换目标都应公布 effortLevel，实际 %v", levels)
	}
	if sc.Catalog.DefaultModel != modelDefault {
		t.Errorf("场景的默认模型应为 %s，实际为 %s", modelDefault, sc.Catalog.DefaultModel)
	}
}

// 覆盖：需求 21.4（插件进程的环境：FAKEACP_SCENARIO_JSON 等继承值被删除，覆盖值生效）。
func TestPluginEnv(t *testing.T) {
	env := pluginEnv([]string{"PATH=/bin", "FAKEACP_SCENARIO_JSON={}", "PRISM_KIRO_CLI=/old", "OTHER=1"}, map[string]string{
		"PRISM_KIRO_CLI": "/fake", "FAKEACP_SCENARIO_JSON": "", "FAKEACP_SCENARIO": "/s.json",
	})
	got := strings.Join(env, "\n")
	for _, want := range []string{"PATH=/bin", "OTHER=1", "PRISM_KIRO_CLI=/fake", "FAKEACP_SCENARIO=/s.json"} {
		if !strings.Contains(got, want) {
			t.Errorf("环境应含 %q：%v", want, env)
		}
	}
	for _, bad := range []string{"FAKEACP_SCENARIO_JSON", "PRISM_KIRO_CLI=/old"} {
		if strings.Contains(got, bad) {
			t.Errorf("环境不应含 %q：%v", bad, env)
		}
	}
}

// 覆盖：需求 6.3（线上键必须是 snake_case；选项标识与切换目标的取法与 real_smoke.py 一致）。
func TestWireHelpers(t *testing.T) {
	if bad := firstNonSnakeKey(map[string]any{"ok": true, "payload": map[string]any{"nativeSessionId": "x"}}); bad != "nativeSessionId" {
		t.Errorf("应发现非 snake_case 的键，得到 %q", bad)
	}
	if bad := firstNonSnakeKey(map[string]any{"plugin_id": "kiro", "list": []any{map[string]any{"mime_type": "image/png"}}}); bad != "" {
		t.Errorf("snake_case 的键不应报告，得到 %q", bad)
	}
	opt := map[string]any{"id": "on", "label": "自动执行（Autopilot）", "target": map[string]any{"option_id": "on"}}
	if optKey(opt) != "on" || optTarget(opt)["option_id"] != "on" {
		t.Errorf("optKey/optTarget = %q/%v", optKey(opt), optTarget(opt))
	}
	if optKey(map[string]any{"key": "claude-haiku-4.5", "value": "x"}) != "claude-haiku-4.5" {
		t.Errorf("没有 target 时应取 key")
	}
	if optTarget(map[string]any{"value": "high"})["option_id"] != "high" {
		t.Errorf("没有 target 时切换目标应为 {option_id: 选项标识}")
	}
}

// 覆盖：需求 21.4（驱动输出把用户主目录替换为 ~，失败说明与 CI 日志不泄露本机路径）。
func TestRedactor(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || len(home) < 3 {
		t.Skip("没有可用的用户主目录")
	}
	r := newRedactor()
	in := "目录 " + filepath.Join(home, "x") + " 与 " + filepath.ToSlash(home) + "/y"
	if short := shortPath(home); short != "" {
		in += " 以及 " + short + `\Temp`
	}
	out := r.apply(in)
	if strings.Contains(out, home) || strings.Contains(out, filepath.ToSlash(home)) || !strings.Contains(out, "~") {
		t.Errorf("脱敏结果 = %q", out)
	}
	if short := shortPath(home); short != "" && strings.Contains(strings.ToLower(out), strings.ToLower(short)) {
		t.Errorf("8.3 短路径应被替换：%q", out)
	}
}
