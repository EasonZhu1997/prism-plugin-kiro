package main

// 本文件是入口的测试（任务 27.1）。TestExecutable 把入口与 fake-kiro-cli 构建到 t.TempDir()，像 Hub 一样以子进程启动
// 插件（不带参数，工作目录为模拟的插件安装目录），在 stdin/stdout 上讲 PluginBridge v4：
//
//   - protocolMismatch：PRISM_PLUGIN_PROTOCOL_VERSION 不是 "4" 时，插件不处理已写入 stdin 的请求，在 stderr 输出中文
//     错误并以退出码 1 结束，stdout 为空。
//   - cliMissing：PRISM_KIRO_CLI 指向不存在的文件（PRISM_PLUGIN_PROTOCOL_VERSION 未设置）时，adapter.probe 返回合法的
//     成功响应，Available 为 false；关闭 stdin 后插件在 10 秒内以退出码 0 结束。
//   - fakeCLI：PRISM_KIRO_CLI 指向 fake-kiro-cli 时，第一次 probe 让插件在后台启动它，并等到它就绪后返回 ready（D12）；
//     关闭 stdin 后插件在 10 秒内以退出码 0 结束，fake-kiro-cli 在 5 秒内读到 stdin 的 EOF 后退出。
//
// 每次运行都检查 stdout 的每一行都是 PluginBridge 消息，stderr 有经 internal/redact 写出的中文日志。子进程的 HOME 与
// USERPROFILE 指向临时目录，PRISM_KIRO_CLI 总是显式设置，测试不依赖本机真实的 kiro-cli 或用户目录。测试辅助以
// mainTest 为前缀命名。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/adapter"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const (
	// mainTestPluginPkg 是入口的包路径，构建出的可执行文件就是插件。
	mainTestPluginPkg = "github.com/EasonZhu1997/prism-plugin-kiro/cmd/kiro-adapter"
	// mainTestBuildTimeout 是构建插件与 fake-kiro-cli 各自的期限（首次构建需要编译依赖）。
	mainTestBuildTimeout = 5 * time.Minute
	// mainTestResponseTimeout 是等待一个响应的上限：adapter.probe 应在 10 秒内返回（需求 7.1），这里留出余量。
	mainTestResponseTimeout = 15 * time.Second
	// mainTestExitDeadline 是关闭 stdin 后插件必须退出的期限。
	mainTestExitDeadline = 10 * time.Second
	// mainTestKiroExitDeadline 是关闭插件的 stdin 后 kiro-cli 必须结束的期限（需求 4.12）。
	mainTestKiroExitDeadline = 5 * time.Second
	// mainTestWaitDelay 是插件退出后等待其 stdout、stderr 关闭的上限（exec.Cmd.WaitDelay）。
	mainTestWaitDelay = 2 * time.Second
	// mainTestTailRunes 是失败说明中附带的 stderr 末尾的字符数。
	mainTestTailRunes = 4000
)

// mainTestACPArgs 是插件启动 kiro-cli 的参数（需求 4.1）。
var mainTestACPArgs = []string{"acp", "--agent-engine=v3"}

// TestKiroWorkDir 检查 kiro-cli 的工作目录取用户主目录（不继承插件的工作目录）；主目录不存在时返回空串，即沿用插件的
// 工作目录，并记录一条中文日志。
// 覆盖：任务 27.1 的 kiro-cli 工作目录（设计 ACP Process Lifecycle）；需求 20.1
func TestKiroWorkDir(t *testing.T) {
	home := t.TempDir()
	var logs bytes.Buffer
	log := redact.NewLogger(&logs, redact.New(home))

	mainTestSetHome(t, home)
	if got := kiroWorkDir(log); got != home {
		t.Errorf("kiroWorkDir() = %q，期望用户主目录 %q", got, home)
	}
	if logs.Len() != 0 {
		t.Errorf("用户主目录可用时不应记录日志，实际为 %s", logs.String())
	}

	mainTestSetHome(t, filepath.Join(home, "missing"))
	if got := kiroWorkDir(log); got != "" {
		t.Errorf("用户主目录不存在时 kiroWorkDir() = %q，期望空串（沿用插件的工作目录）", got)
	}
	if !strings.Contains(logs.String(), string(msgNoHomeDir)) {
		t.Errorf("用户主目录不存在时应记录日志 %q，实际为 %s", msgNoHomeDir, logs.String())
	}
}

// TestExecutable 构建入口与 fake-kiro-cli，以子进程运行插件，检查协议版本校验、adapter.probe 的响应、stdout 的内容与
// 关闭 stdin 后的退出（见文件开头）。
// 覆盖：需求 4.12、6.4、6.6、20.1
func TestExecutable(t *testing.T) {
	if testing.Short() {
		t.Skip("短测试模式下跳过需要构建可执行文件的测试")
	}
	bin := t.TempDir()
	plugin := mainTestBuild(t, bin)
	ctx, cancel := context.WithTimeout(context.Background(), mainTestBuildTimeout)
	fakeCLI, err := fakeacp.BuildCLI(ctx, bin)
	cancel()
	if err != nil {
		t.Fatalf("构建 fake-kiro-cli 失败：%v", err)
	}

	t.Run("protocolMismatch", func(t *testing.T) { mainTestProtocolMismatch(t, plugin) })
	t.Run("cliMissing", func(t *testing.T) { mainTestCLIMissing(t, plugin) })
	t.Run("fakeCLI", func(t *testing.T) { mainTestFakeCLI(t, plugin, fakeCLI) })
}

// mainTestProtocolMismatch：PRISM_PLUGIN_PROTOCOL_VERSION 为 "5" 时，插件在 stderr 输出中文错误并以退出码 1 结束，不回复
// 已写入 stdin 的 probe，stdout 为空。
// 覆盖：需求 6.6、6.4、20.1
func mainTestProtocolMismatch(t *testing.T, plugin string) {
	home := t.TempDir()
	p := mainTestStart(t, plugin, mainTestEnv(home, map[string]string{
		envProtocolVersion: "5",
		kiro.EnvKiroCLI:    filepath.Join(home, "missing", mainTestExeName("kiro-cli")),
	}))
	// 版本检查若被跳过，插件会在 stdout 回复这个请求。插件可能已经退出，写入失败不影响结论。
	_, _ = p.stdin.Write(mainTestRequestLine("main-test-mismatch", "adapter.probe"))
	_ = p.stdin.Close()
	code, exited := p.wait(mainTestExitDeadline)
	if !exited {
		t.Fatalf("协议版本不匹配时插件应立即退出，%s 内仍在运行；stderr：\n%s", mainTestExitDeadline, p.stderrTail())
	}
	if code != exitError {
		t.Errorf("协议版本不匹配时退出码为 %d，期望 %d", code, exitError)
	}
	if lines, partial := p.out.snapshot(); len(lines) > 0 || len(partial) > 0 {
		t.Errorf("协议版本不匹配时 stdout 应为空，实际为 %q（未结束的行 %q）", lines, partial)
	}
	stderr := p.errOut.String()
	if !strings.Contains(stderr, string(msgProtocolMismatch)) || !strings.Contains(stderr, "hub_protocol_version=5") {
		t.Errorf("stderr 应有说明协议版本不匹配的中文错误（含 Hub 传入的版本 5），实际为：\n%s", stderr)
	}
}

// mainTestCLIMissing：PRISM_KIRO_CLI 指向不存在的文件时，adapter.probe 仍返回成功响应：Available 为 false，诊断为
// not_installed/location_invalid，detail 提到 PRISM_KIRO_CLI 且不含用户主目录的绝对路径。PRISM_PLUGIN_PROTOCOL_VERSION
// 未设置时插件照常启动（与 SDK 的语义一致）。关闭 stdin 后插件在 10 秒内以退出码 0 结束，stdout 只有这次 probe 的响应。
// 覆盖：需求 6.4、4.12、20.1、6.6（未设置时不拒绝）；另见 7.11、3.3
func mainTestCLIMissing(t *testing.T, plugin string) {
	home := t.TempDir()
	missing := filepath.Join(home, "missing", mainTestExeName("kiro-cli"))
	p := mainTestStart(t, plugin, mainTestEnv(home, map[string]string{kiro.EnvKiroCLI: missing}))

	c := mainTestCapability(t, p.call(t, "adapter.probe"))
	d := c.Diagnostics
	if c.Available || d.State != kiro.DiagStateNotInstalled || d.Code != kiro.DiagCodeLocationInvalid {
		t.Errorf("PRISM_KIRO_CLI 无效时应为 Available=false 与 not_installed/location_invalid，实际 Available=%v，诊断 %s/%s",
			c.Available, d.State, d.Code)
	}
	if strings.TrimSpace(c.UnavailableReason) == "" {
		t.Error("Available 为 false 时 unavailable_reason 不应为空")
	}
	if !strings.Contains(d.Detail, kiro.EnvKiroCLI) || mainTestHasPath(d.Detail, home) {
		t.Errorf("诊断的 detail 应提到 %s 且不含用户主目录的绝对路径，实际为 %q", kiro.EnvKiroCLI, d.Detail)
	}

	p.closeAndWait(t)
	p.checkStdout(t)
	p.checkLogs(t, home)
}

// mainTestFakeCLI：PRISM_KIRO_CLI 指向 fake-kiro-cli 时，冷启动后的第一次 probe 让插件在后台启动一个 kiro-cli acp
// --agent-engine=v3，并等到它就绪后返回 ready（Available 为 true，D12），整个 probe 在 10 秒内返回。关闭 stdin 后插件在
// 10 秒内以退出码 0 结束；插件启动过的每个 fake-kiro-cli 进程都在 stdin 关闭后 5 秒内以退出码 0 退出（读到 stdin 的 EOF，
// 不是被强制结束）。initialize 的 clientInfo.version 为插件版本。
// 覆盖：需求 4.12、6.4、20.1、7.1、7.2、7.3，D12；另见 4.3
func mainTestFakeCLI(t *testing.T, plugin, fakeCLI string) {
	home := t.TempDir()
	records := filepath.Join(t.TempDir(), "records")
	p := mainTestStart(t, plugin, mainTestEnv(home, map[string]string{
		envProtocolVersion:      pluginbridge.ProtocolVersion,
		kiro.EnvKiroCLI:         fakeCLI,
		fakeacp.EnvScenarioJSON: "{}",
		fakeacp.EnvRecordDir:    records,
	}))

	// 冷启动后的第一次 probe 就等到 kiro-cli 完成 initialize 与确认连接的 session/list（D12，至多等待 5 秒），返回 ready，
	// 不需要再次 probe；整个 probe 仍在 10 秒内返回（需求 7.1）。
	start := time.Now()
	c := mainTestCapability(t, p.call(t, "adapter.probe"))
	if elapsed := time.Since(start); elapsed > adapter.DefaultProbeTimeout {
		t.Errorf("adapter.probe 应在 %s 内返回，实际耗时 %s", adapter.DefaultProbeTimeout, elapsed)
	}
	if !c.Available || c.Diagnostics.State != kiro.DiagStateReady {
		t.Fatalf("冷启动后的第一次 probe 应等到 Kiro CLI 就绪并返回 ready，实际为 Available=%v，诊断 %s/%s：%s；stderr：\n%s",
			c.Available, c.Diagnostics.State, c.Diagnostics.Code, c.Diagnostics.Summary, p.stderrTail())
	}

	closedAt := time.Now()
	p.closeAndWait(t)
	p.checkStdout(t)
	p.checkLogs(t, home)

	log, err := fakeacp.ReadLogDir(records)
	if err != nil {
		t.Fatalf("读取 fake-kiro-cli 的记录失败：%v", err)
	}
	acp := 0
	for _, s := range log.Starts() {
		if slices.Equal(s.Args, mainTestACPArgs) {
			acp++
		}
	}
	if acp != 1 {
		t.Errorf("插件应恰好启动一个 kiro-cli %s 进程，实际启动记录为 %+v", strings.Join(mainTestACPArgs, " "), log.Starts())
	}
	exits := map[string]fakeacp.Record{}
	for _, e := range log.Exits() {
		exits[e.Proc] = e
	}
	for _, s := range log.Starts() {
		e, ok := exits[s.Proc]
		switch {
		case !ok:
			t.Errorf("fake-kiro-cli 进程 %s（参数 %v）没有退出记录：插件退出时它仍在运行或被强制结束", s.Proc, s.Args)
		case e.Time.Sub(closedAt) > mainTestKiroExitDeadline:
			t.Errorf("fake-kiro-cli 进程 %s（参数 %v）在插件的 stdin 关闭 %s 之后才退出，超过 %s", s.Proc, s.Args,
				e.Time.Sub(closedAt), mainTestKiroExitDeadline)
		case e.ExitCode == nil || *e.ExitCode != 0:
			t.Errorf("fake-kiro-cli 进程 %s（参数 %v）应以退出码 0 退出，实际退出记录为 %+v", s.Proc, s.Args, e)
		}
	}
	if inits := log.Calls("initialize"); len(inits) != 1 {
		t.Errorf("应发送一次 initialize，实际 %d 次", len(inits))
	} else {
		var params struct {
			ClientInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
		}
		if err := json.Unmarshal(inits[0].Params, &params); err != nil ||
			params.ClientInfo.Name != kiro.ClientInfoName || params.ClientInfo.Version != adapter.PluginVersion {
			t.Errorf("initialize 的 clientInfo 应为 %s %s，实际参数为 %s", kiro.ClientInfoName, adapter.PluginVersion, inits[0].Params)
		}
	}
}

// ---- 构建与环境 ----

// mainTestBuild 用 go build 把入口构建到 dir，返回可执行文件的路径。
func mainTestBuild(t *testing.T, dir string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), mainTestBuildTimeout)
	defer cancel()
	out := filepath.Join(dir, mainTestExeName("prism-plugin-kiro"))
	output, err := exec.CommandContext(ctx, mainTestGoTool(), "build", "-o", out, mainTestPluginPkg).CombinedOutput()
	if err != nil {
		t.Fatalf("构建插件失败：%v\n%s", err, output)
	}
	return out
}

// mainTestGoTool 返回 go 命令：GOROOT 已设置且其中有 go 时用它，否则在 PATH 中查找（与 fakeacp.BuildCLI 一致）。
func mainTestGoTool() string {
	if root := os.Getenv("GOROOT"); root != "" {
		candidate := filepath.Join(root, "bin", mainTestExeName("go"))
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return "go"
}

// mainTestExeName 返回当前平台的可执行文件名（Windows 上带 .exe）。
func mainTestExeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// mainTestSetHome 让 os.UserHomeDir 返回 dir（Windows 上读 USERPROFILE，其他平台读 HOME），测试结束时恢复。
func mainTestSetHome(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

// mainTestEnv 返回插件子进程的环境变量：继承当前环境，HOME 与 USERPROFILE 改为 home，再按 overrides 设置。
// PRISM_PLUGIN_PROTOCOL_VERSION、PRISM_KIRO_CLI 与 FAKEACP_* 先一律删除，不受外部环境影响；值为空的变量只删除、不设置。
// 同名变量在 Windows 上不区分大小写。
func mainTestEnv(home string, overrides map[string]string) []string {
	set := map[string]string{
		"HOME":                  home,
		"USERPROFILE":           home,
		envProtocolVersion:      "",
		kiro.EnvKiroCLI:         "",
		fakeacp.EnvScenario:     "",
		fakeacp.EnvScenarioJSON: "",
		fakeacp.EnvRecordDir:    "",
		fakeacp.EnvGateDir:      "",
	}
	maps.Copy(set, overrides)
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		overridden := false
		for key := range set {
			if name == key || (runtime.GOOS == "windows" && strings.EqualFold(name, key)) {
				overridden = true
				break
			}
		}
		if !overridden {
			env = append(env, kv)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(set)) {
		if v := set[key]; v != "" {
			env = append(env, key+"="+v)
		}
	}
	return env
}

// mainTestRequestLine 编码一行参数为空对象的 PluginBridge 请求（以换行结尾）。
func mainTestRequestLine(id, method string) []byte {
	line, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": map[string]any{}})
	return append(line, '\n')
}

// mainTestHasPath 报告 text 是否含有 path：原样，或按 Go 字符串字面量转义反斜杠后的写法（日志的带引号字段值）。
func mainTestHasPath(text, path string) bool {
	return strings.Contains(text, path) || strings.Contains(text, strings.ReplaceAll(path, `\`, `\\`))
}

// mainTestCapability 确认 resp 是 adapter.probe 的合法成功响应：ok 为 true、没有 error，载荷按 PluginBridge v4 的
// snake_case 规则解码为 SDK 的 Capability，plugin_id 为 kiro、集成方式为 protocol-native，并带 component 为 Kiro CLI
// 的诊断。Kiro CLI 不可用时同样是成功响应（需求 7.11）。
func mainTestCapability(t *testing.T, resp mainTestResponse) pluginbridge.Capability {
	t.Helper()
	if !resp.OK || resp.Error != nil {
		t.Fatalf("adapter.probe 应返回成功响应，实际 ok=%v，error=%+v", resp.OK, resp.Error)
	}
	var c pluginbridge.Capability
	if err := bridgeserver.UnmarshalWire(resp.Payload, &c); err != nil {
		t.Fatalf("adapter.probe 的载荷不是合法的 PluginBridge v4 Capability：%v（%.300s）", err, resp.Payload)
	}
	if c.PluginID != adapter.PluginID || c.IntegrationMode != pluginbridge.IntegrationModeProtocolNative {
		t.Fatalf("adapter.probe 应返回 plugin_id=%s、integration_mode=%s，实际为 %q、%q", adapter.PluginID,
			pluginbridge.IntegrationModeProtocolNative, c.PluginID, c.IntegrationMode)
	}
	if c.Diagnostics == nil || c.Diagnostics.State == "" || c.Diagnostics.Component != kiro.DiagnosticComponent {
		t.Fatalf("adapter.probe 应带 component 为 %s 的诊断，实际为 %+v", kiro.DiagnosticComponent, c.Diagnostics)
	}
	return c
}

// ---- 插件子进程 ----

// mainTestResponse 是一行响应信封 {"id","ok","payload","error"}。
type mainTestResponse struct {
	ID      string          `json:"id"`
	OK      bool            `json:"ok"`
	Payload json.RawMessage `json:"payload"`
	Error   *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// mainTestPlugin 是以子进程运行的插件，测试相当于 Hub：向 stdin 写请求，stdout 按行收集，stderr 整体收集。
type mainTestPlugin struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	out    *mainTestLines
	errOut *mainTestBuffer
	done   chan struct{} // cmd.Wait 已返回：进程已退出，stdout 与 stderr 已读完
	nextID int
	sent   map[string]bool // 本测试发出的请求 ID
}

// mainTestStart 以 env 启动插件可执行文件 exe（不带参数），工作目录是新的临时目录，相当于 Hub 从插件安装目录启动
// 插件。测试结束时仍在运行的插件被强制结束。
func mainTestStart(t *testing.T, exe string, env []string) *mainTestPlugin {
	t.Helper()
	cmd := exec.Command(exe)
	cmd.Dir = t.TempDir()
	cmd.Env = env
	cmd.WaitDelay = mainTestWaitDelay
	p := &mainTestPlugin{
		cmd:    cmd,
		out:    &mainTestLines{changed: make(chan struct{})},
		errOut: &mainTestBuffer{},
		done:   make(chan struct{}),
		sent:   map[string]bool{},
	}
	cmd.Stdout, cmd.Stderr = p.out, p.errOut
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("创建插件的 stdin 管道失败：%v", err)
	}
	p.stdin = stdin
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动插件失败：%v", err)
	}
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		_ = p.stdin.Close()
		if _, exited := p.wait(mainTestExitDeadline); !exited {
			t.Errorf("测试结束时插件仍在运行，已强制结束；stderr：\n%s", p.stderrTail())
		}
	})
	return p
}

// call 发出一个参数为空对象的请求并返回同一 ID 的响应；mainTestResponseTimeout 内没有响应时测试失败。
func (p *mainTestPlugin) call(t *testing.T, method string) mainTestResponse {
	t.Helper()
	p.nextID++
	id := fmt.Sprintf("main-test-%d", p.nextID)
	p.sent[id] = true
	from := p.out.count()
	if _, err := p.stdin.Write(mainTestRequestLine(id, method)); err != nil {
		t.Fatalf("写入 %s 请求失败：%v；stderr：\n%s", method, err, p.stderrTail())
	}
	resp, ok := p.out.waitResponse(id, from, mainTestResponseTimeout, p.done)
	if !ok {
		t.Fatalf("%s 在 %s 内没有响应（或插件已退出）；stderr：\n%s", method, mainTestResponseTimeout, p.stderrTail())
	}
	return resp
}

// wait 等待插件退出，至多 limit：返回退出码，以及是否在期限内退出。超时时强制结束插件，退出码为 -1。
func (p *mainTestPlugin) wait(limit time.Duration) (int, bool) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-p.done:
		return p.cmd.ProcessState.ExitCode(), true
	case <-timer.C:
		_ = p.cmd.Process.Kill()
		<-p.done
		return -1, false
	}
}

// closeAndWait 关闭插件的 stdin（相当于 Hub 结束会话），要求插件在 mainTestExitDeadline 内以退出码 0 结束。
func (p *mainTestPlugin) closeAndWait(t *testing.T) {
	t.Helper()
	_ = p.stdin.Close()
	code, exited := p.wait(mainTestExitDeadline)
	if !exited {
		t.Fatalf("关闭 stdin 后插件没有在 %s 内退出，已强制结束；stderr：\n%s", mainTestExitDeadline, p.stderrTail())
	}
	if code != exitOK {
		t.Fatalf("关闭 stdin 后插件的退出码为 %d，期望 %d；stderr：\n%s", code, exitOK, p.stderrTail())
	}
}

// checkStdout 在插件退出后检查 stdout 只含 PluginBridge 消息（需求 6.4）：每一行都是 JSON 对象，或者是带本测试发出的
// id 与布尔 ok 的响应信封（每个 id 恰好一个响应），或者是 event 为 plugin.event、history.stream 且带 payload 的事件
// 信封，没有信封之外的字段；最后没有未以换行结尾的输出。
func (p *mainTestPlugin) checkStdout(t *testing.T) {
	t.Helper()
	lines, partial := p.out.snapshot()
	if len(partial) > 0 {
		t.Errorf("stdout 的最后一行没有以换行结尾：%.300q", partial)
	}
	responses := map[string]int{}
	for _, line := range lines {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Errorf("stdout 出现不是 JSON 对象的行（stdout 只能写 PluginBridge 消息）：%.300q", line)
			continue
		}
		var envelope struct {
			ID    *string `json:"id"`
			OK    *bool   `json:"ok"`
			Event string  `json:"event"`
		}
		_ = json.Unmarshal([]byte(line), &envelope)
		allowed := map[string]bool{"id": true, "ok": true, "payload": true, "error": true}
		switch {
		case envelope.ID != nil:
			responses[*envelope.ID]++
			if !p.sent[*envelope.ID] {
				t.Errorf("stdout 出现不是本测试所发请求的响应：%.300s", line)
			}
			if envelope.OK == nil {
				t.Errorf("响应缺少布尔字段 ok：%.300s", line)
			}
		case envelope.Event == bridgeserver.EventPluginEvent || envelope.Event == bridgeserver.EventHistoryStream:
			allowed = map[string]bool{"event": true, "payload": true}
			if _, ok := fields["payload"]; !ok {
				t.Errorf("事件缺少 payload：%.300s", line)
			}
		default:
			t.Errorf("stdout 出现既不是响应也不是 PluginBridge 事件的行：%.300s", line)
			continue
		}
		for key := range fields {
			if !allowed[key] {
				t.Errorf("stdout 的行含有信封之外的字段 %q：%.300s", key, line)
			}
		}
	}
	for id := range p.sent {
		if responses[id] != 1 {
			t.Errorf("请求 %s 应恰好有一个响应，实际 %d 个", id, responses[id])
		}
	}
}

// checkLogs 在插件退出后检查 stderr：有经 internal/redact 的 Logger 写出的中文日志（带 plugin=kiro 的启动与退出日志），
// 且不含用户主目录 home 的绝对路径（日志已脱敏）。
// 覆盖：需求 20.1；另见 20.3、20.4
func (p *mainTestPlugin) checkLogs(t *testing.T, home string) {
	t.Helper()
	stderr := p.errOut.String()
	for _, msg := range []redact.Message{msgStarted, msgExited} {
		if !strings.Contains(stderr, string(msg)) {
			t.Errorf("stderr 应有中文日志 %q，实际为：\n%s", msg, mainTestTail(stderr))
		}
	}
	if !strings.Contains(stderr, "plugin=kiro") {
		t.Errorf("stderr 的日志应带 plugin=kiro，实际为：\n%s", mainTestTail(stderr))
	}
	if mainTestHasPath(stderr, home) {
		t.Errorf("stderr 含有用户主目录的绝对路径 %s，日志应经脱敏：\n%s", home, mainTestTail(stderr))
	}
}

// stderrTail 返回插件 stderr 的末尾，用于失败说明。
func (p *mainTestPlugin) stderrTail() string { return mainTestTail(p.errOut.String()) }

// mainTestTail 返回 s 的最后 mainTestTailRunes 个字符。
func mainTestTail(s string) string {
	r := []rune(s)
	if len(r) <= mainTestTailRunes {
		return s
	}
	return "…" + string(r[len(r)-mainTestTailRunes:])
}

// mainTestLines 收集插件的 stdout：按换行切分为行，最后没有换行的部分留在 partial 中。并发安全。
type mainTestLines struct {
	mu      sync.Mutex
	lines   []string
	partial []byte
	changed chan struct{} // 收到新数据时关闭并换新
}

func (w *mainTestLines) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.partial = append(w.partial, b...)
	for {
		i := bytes.IndexByte(w.partial, '\n')
		if i < 0 {
			break
		}
		w.lines = append(w.lines, string(w.partial[:i]))
		w.partial = w.partial[i+1:]
	}
	close(w.changed)
	w.changed = make(chan struct{})
	return len(b), nil
}

// count 返回目前已收到的完整行数。
func (w *mainTestLines) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.lines)
}

// snapshot 返回目前已收到的完整行与未结束的部分（副本）。
func (w *mainTestLines) snapshot() ([]string, []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.lines), slices.Clone(w.partial)
}

// waitResponse 等待第 from 行之后 id 等于 id 的响应，至多 timeout；超时或插件已退出（done 关闭）时 ok 为 false。
func (w *mainTestLines) waitResponse(id string, from int, timeout time.Duration, done <-chan struct{}) (mainTestResponse, bool) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	next := from
	exited := false
	for {
		w.mu.Lock()
		for ; next < len(w.lines); next++ {
			var resp mainTestResponse
			if json.Unmarshal([]byte(w.lines[next]), &resp) == nil && resp.ID == id {
				w.mu.Unlock()
				return resp, true
			}
		}
		changed := w.changed
		w.mu.Unlock()
		if exited {
			return mainTestResponse{}, false
		}
		select {
		case <-changed:
		case <-done:
			exited = true // stdout 已读完：再检查一遍已收到的行
		case <-timer.C:
			return mainTestResponse{}, false
		}
	}
}

// mainTestBuffer 是并发安全的 bytes.Buffer，收集插件的 stderr。
type mainTestBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *mainTestBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *mainTestBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
