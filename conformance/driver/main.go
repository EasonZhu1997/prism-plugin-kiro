// Command driver 是 prism-plugin-kiro 的 stdio 一致性驱动（Conformance_Suite，需求 21.4）。
//
// 驱动以子进程启动已构建的插件可执行文件（不带参数，与 Hub 一致），在 stdin/stdout 上讲 PluginBridge v4
// （每行一个 JSON，字段为 snake_case，见 SDK 的 stdio_server.go 与 types.go），并经环境变量 PRISM_KIRO_CLI
// 让插件使用 Fake_ACP_Agent 的可执行入口 fake-kiro-cli。场景取自内嵌的 testdata/conformance.json；fake 的记录
// 写在工作目录的 records/ 中，驱动据此确认插件对 Kiro 一侧的调用。
//
// 依次验证 probe、discover、listSessions、attachSession 与 conversation.select、openDraft、controlDraft、
// startDraftWithMessage、subscribe、waitForRun、回复片段突发时进度事件的合并（设计决定 D15）、带选择的草稿、
// readHistoryStream、controlSession（model.switch、reasoning.switch、plan.set、permission.switch 与 rename）、工具审批、
// interrupt、delete 与 close，最后用 fake 的记录确认插件只调用了已公布的方法、每次用完会话都以 session/close 关闭、没有
// 留下打开的会话。插件 stdout 的每一行全程受检（只写 PluginBridge 消息、字段为 snake_case、单行小于 2 MiB），收到的
// Plugin_Event 中也不得有只带 summary、既无 text 又无 run_id 的 session.updated（设计决定 D13），违反时所在步骤失败。
//
// 用法：
//
//	go run ./conformance/driver -plugin <插件可执行文件> [-fake-cli <fake-kiro-cli>] [-work-dir <目录>] [-timeout 3m]
//
// 不给 -fake-cli 时，驱动在工作目录中构建 fake-kiro-cli（需要在本仓库内运行，并能使用 go 命令）。
//
// 退出码：0 全部通过；1 有检查不通过；2 参数错误或无法准备运行环境。
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// scenarioJSON 是一致性场景（Fake_ACP_Agent 的场景文件），内嵌在驱动中，运行时写到工作目录。
//
//go:embed testdata/conformance.json
var scenarioJSON []byte

const (
	exitPass  = 0
	exitFail  = 1
	exitUsage = 2
)

// 插件进程的环境变量。
const (
	envKiroCLI         = "PRISM_KIRO_CLI"
	envProtocolVersion = "PRISM_PLUGIN_PROTOCOL_VERSION"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// options 是命令行参数。
type options struct {
	plugin  string
	fakeCLI string
	workDir string
	timeout time.Duration
}

// run 解析参数、准备运行环境并依次执行全部步骤，返回退出码。stdout 输出进度与结论，stderr 输出参数错误。
func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("driver", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opt options
	fs.StringVar(&opt.plugin, "plugin", "", "插件可执行文件的路径（必填；Windows 上为 .exe）")
	fs.StringVar(&opt.fakeCLI, "fake-cli", "", "fake-kiro-cli 可执行文件的路径；为空时在工作目录中构建")
	fs.StringVar(&opt.workDir, "work-dir", "", "工作目录（场景、fake 记录、草稿目录）；为空时新建临时目录，全部通过后删除")
	fs.DurationVar(&opt.timeout, "timeout", 3*time.Minute, "整个运行的总时限")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法：driver -plugin <插件可执行文件> [-fake-cli <fake-kiro-cli>] [-work-dir <目录>] [-timeout 3m]")
		fmt.Fprintln(stderr, "以 stdio 驱动 prism-plugin-kiro 插件，后端为 Fake_ACP_Agent；全部通过时退出码为 0。")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "driver：不接受位置参数 %q\n", fs.Arg(0))
		return exitUsage
	}
	red := newRedactor()
	usage := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "driver：%s\n", red.apply(fmt.Sprintf(format, a...)))
		return exitUsage
	}
	if opt.plugin == "" {
		return usage("缺少 -plugin（插件可执行文件的路径）")
	}
	if opt.timeout <= 0 {
		return usage("-timeout 必须大于 0")
	}
	sc, err := fakeacp.ParseScenario(scenarioJSON)
	if err != nil {
		return usage("内嵌的场景无效：%v", err)
	}
	plugin, err := executable(opt.plugin)
	if err != nil {
		return usage("插件可执行文件不可用：%v", err)
	}

	work, removeWork, err := prepareWorkDir(opt.workDir)
	if err != nil {
		return usage("准备工作目录失败：%v", err)
	}
	// 之后的准备步骤失败时，先删除本次新建的临时工作目录，再报告错误。
	setupFail := func(format string, a ...any) int {
		if removeWork {
			removeAll(work)
		}
		return usage(format, a...)
	}
	d := &driver{
		out: stdout, red: red, sc: sc, work: work,
		recordDir: filepath.Join(work, "records"),
		gateDir:   filepath.Join(work, "gates"),
		draftCwd:  filepath.Join(work, "draft-project"),
		deadline:  time.Now().Add(opt.timeout),
	}
	for _, dir := range []string{d.gateDir, d.draftCwd} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return setupFail("创建目录失败：%v", err)
		}
	}
	scenarioPath := filepath.Join(work, "scenario.json")
	if err := os.WriteFile(scenarioPath, scenarioJSON, 0o644); err != nil {
		return setupFail("写入场景文件失败：%v", err)
	}
	fakeCLI := opt.fakeCLI
	if fakeCLI == "" {
		d.printf("未指定 -fake-cli，正在构建 fake-kiro-cli……")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		fakeCLI, err = fakeacp.BuildCLI(ctx, filepath.Join(work, "bin"))
		cancel()
		if err != nil {
			return setupFail("%v（请在插件仓库内运行，或用 -fake-cli 指定已构建的 fake-kiro-cli）", err)
		}
	}
	if fakeCLI, err = executable(fakeCLI); err != nil {
		return setupFail("fake-kiro-cli 不可用：%v", err)
	}

	env := pluginEnv(os.Environ(), map[string]string{
		envProtocolVersion:      "4",
		envKiroCLI:              fakeCLI,
		fakeacp.EnvScenario:     scenarioPath,
		fakeacp.EnvRecordDir:    d.recordDir,
		fakeacp.EnvGateDir:      d.gateDir,
		fakeacp.EnvScenarioJSON: "",
	})
	d.plugin, err = startPlugin(plugin, work, env)
	if err != nil {
		return setupFail("启动插件失败：%v", err)
	}

	code := d.runAll()
	if code == exitPass && removeWork {
		removeAll(work)
	} else if code != exitPass {
		d.printf("工作目录（含 fake 记录 records/ 与插件 stderr 日志 plugin-stderr.log）：%s", work)
	}
	return code
}

// executable 返回 path 的绝对路径，并确认它是一个文件。
func executable(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s 是目录", abs)
	}
	return abs, nil
}

// prepareWorkDir 返回工作目录的规范路径（解析符号链接，Windows 上展开 8.3 短路径）；未指定时新建临时目录，
// 并报告是否应在全部通过后删除。
func prepareWorkDir(dir string) (string, bool, error) {
	remove := dir == ""
	if remove {
		tmp, err := os.MkdirTemp("", "prism-kiro-conformance-")
		if err != nil {
			return "", false, err
		}
		dir = tmp
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", false, err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", false, err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	return abs, remove, nil
}

// removeAll 删除工作目录；Windows 上 fake 进程可能还在写最后的记录，失败时稍后重试。
func removeAll(dir string) {
	for i := 0; i < 20; i++ {
		if err := os.RemoveAll(dir); err == nil {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// pluginEnv 在 base 上设置 overrides：同名变量（Windows 上不区分大小写）先删除，值为空的只删除不设置。
// FAKEACP_SCENARIO_JSON 的优先级高于 FAKEACP_SCENARIO，因此必须删除继承来的值。
func pluginEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		drop := false
		for k := range overrides {
			if strings.EqualFold(name, k) {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	for k, v := range overrides {
		if v != "" {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// driver 保存一次运行的状态：插件进程、fake 记录目录，以及前面步骤得到的会话与 Turn。
type driver struct {
	out       io.Writer
	red       *redactor
	sc        *fakeacp.Scenario
	work      string
	recordDir string
	gateDir   string
	draftCwd  string
	deadline  time.Time
	plugin    *pluginProc
	closed    bool // adapter.close 已发出

	// 会话 A：草稿 D1 新建的会话，之后用于切换、审批、中断与删除。
	sessA  obj
	sidA   string
	runA   string // 首个 Turn 的 Run_ID
	subA   string
	evSubA int // 订阅 A 之后的第一个事件序号
	markA  recMark
	// 会话 B：草稿 D2（带选择）新建的会话。
	sidB string
	// 历史会话第一次读取得到的 (turn_id, order_key)，按推送顺序（从新到旧）。
	historyIDs [][2]string
}

// step 是一个编号步骤。
type step struct {
	title string
	run   func(c *checker) error
}

// errStop 表示步骤的前提不满足，后续检查无法进行（失败说明已记入 checker）。
var errStop = errors.New("前提不满足，停止本步骤")

func (d *driver) printf(format string, a ...any) {
	fmt.Fprintln(d.out, d.red.apply(fmt.Sprintf(format, a...)))
}

// budget 返回 want 与总时限剩余时间中较小的一个（至少 1 毫秒）。
func (d *driver) budget(want time.Duration) time.Duration {
	left := time.Until(d.deadline)
	if left < want {
		want = left
	}
	if want < time.Millisecond {
		want = time.Millisecond
	}
	return want
}

// runAll 依次执行全部步骤；任一步骤失败即停止，输出中文原因并返回 exitFail。
func (d *driver) runAll() int {
	steps := d.steps()
	d.printf("prism-plugin-kiro 一致性检查：共 %d 个步骤，后端为 Fake_ACP_Agent（fake-kiro-cli）", len(steps))
	for i, s := range steps {
		n := i + 1
		d.printf("[步骤 %d/%d] %s", n, len(steps), s.title)
		c := &checker{}
		var err error
		if time.Now().After(d.deadline) {
			err = fmt.Errorf("超过总时限")
		} else {
			err = s.run(c)
		}
		if err != nil && !errors.Is(err, errStop) {
			c.fail("%v", err)
		}
		for _, v := range d.plugin.takeViolations() {
			c.fail("协议违规：%s", v)
		}
		if c.failed() {
			for _, f := range c.fails {
				d.printf("  失败：%s", f)
			}
			d.printf("一致性检查失败：步骤 %d（%s）有 %d 项不符合要求", n, s.title, len(c.fails))
			d.dump()
			d.shutdown()
			return exitFail
		}
		d.printf("  通过")
	}
	d.printf("一致性检查通过：%d 个步骤全部通过", len(steps))
	d.shutdown()
	return exitPass
}

// shutdown 结束插件进程（关闭 stdin，10 秒内未退出则强制结束），并把插件 stderr 写到工作目录。
func (d *driver) shutdown() {
	if d.plugin == nil {
		return
	}
	d.plugin.stop(10 * time.Second)
	lines := d.plugin.stderrLines()
	_ = os.WriteFile(filepath.Join(d.work, "plugin-stderr.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

// dump 输出失败时的上下文：最近的插件事件与插件 stderr 的末尾。
func (d *driver) dump() {
	events := d.plugin.eventsSince(0)
	if len(events) > 12 {
		events = events[len(events)-12:]
	}
	d.printf("--- 最近收到的插件事件（%d 个）---", len(events))
	for _, ev := range events {
		if ev.Name == eventPlugin {
			d.printf("  plugin.event type=%s status=%s session=%s summary=%q", ev.pluginType(), str(ev.Event["status"]), ev.sessionID(), clip(str(ev.Event["summary"]), 80))
		} else {
			d.printf("  history.stream stream=%s type=%s source=%s", str(ev.Body["stream_id"]), str(ev.Body["type"]), str(ev.Body["source"]))
		}
	}
	lines := d.plugin.stderrLines()
	if len(lines) > 30 {
		lines = lines[len(lines)-30:]
	}
	d.printf("--- 插件 stderr 末尾（%d 行）---", len(lines))
	for _, l := range lines {
		d.printf("  %s", clip(l, 300))
	}
}

// callOK 发出请求并要求响应 ok 为 true，返回载荷与耗时。
func (d *driver) callOK(method string, params any, timeout time.Duration) (response, time.Duration, error) {
	resp, elapsed, err := d.plugin.call(method, params, d.budget(timeout))
	if err != nil {
		return resp, elapsed, err
	}
	if !resp.OK {
		return resp, elapsed, fmt.Errorf("%s 返回 ok 为 false（%s）", method, resp.errText())
	}
	return resp, elapsed, nil
}

// callObj 发出请求，要求 ok 为 true 且载荷为对象。
func (d *driver) callObj(method string, params any) (obj, error) {
	resp, _, err := d.callOK(method, params, callTimeout)
	if err != nil {
		return nil, err
	}
	m, err := decodeObj(resp.Payload)
	if err != nil {
		return nil, fmt.Errorf("%s：%v", method, err)
	}
	return m, nil
}

// callTimeout 是 waitForRun 以外请求的等待上限：插件应在 28 秒内响应（需求 6.2），这里留出 1 秒余量。
const callTimeout = 29 * time.Second

// isStale 报告失败响应的消息是否以 control_target_stale: 开头。
func isStale(resp response) bool {
	return !resp.OK && strings.HasPrefix(strings.TrimSpace(resp.Message), stalePrefix)
}
