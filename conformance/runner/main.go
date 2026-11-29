// Command runner 是 prism-plugin-kiro 一致性套件（Conformance_Suite）的统一入口。Windows、macOS 与 Linux 上都在
// 仓库根目录用同一条命令运行（需求 21.5）：
//
//	go run ./conformance/runner [-plugin-pkg <Go 包> | -plugin <插件可执行文件>] [-timeout 3m]
//
// conformance/run.sh 与 conformance/run.ps1 只是调用这条命令的便捷脚本。runner 依次执行四步，任何一步失败都输出
// 中文原因并以非 0 退出码结束：
//
//  1. 自检 Manifest 校验器：把 conformance/validate_manifest 构建到临时目录，用 go.mod 锁定版本 SDK 的
//     conformance/manifest.valid.json（必须通过）与 manifest.invalid-unknown-field.json（必须被判为不符合 schema）
//     确认校验器确实在执行 schema，之后的通过结果才可信。
//  2. 严格校验本插件 Manifest：pluginbridge-plugin.yaml 必须符合同一 SDK 的 conformance/manifest.schema.json，没有任何
//     豁免（需求 2.5）。
//  3. 构建：把插件（默认 ./cmd/kiro-adapter）、fake-kiro-cli 与 stdio 一致性驱动构建到同一个临时目录，Windows 上带 .exe。
//  4. 运行驱动：conformance/driver 经 stdio 启动插件，以 fake-kiro-cli 为后端逐步验证（需求 21.4）。驱动的输出原样显示；
//     驱动失败时保留它自己的工作目录（fake 记录与插件 stderr 日志）并给出位置。
//
// SDK 目录取自 Go 模块缓存（go list -m github.com/Rokid-Prism/prism-plugin-sdk），不读取相邻目录的 SDK checkout。全部 go
// 子命令都在仓库根目录运行，并设置 GOWORK=off（避免外层的 go.work 替换依赖）与当前平台的 GOOS、GOARCH（构建出的可执行
// 文件要在本机运行）。参数中的相对路径一律相对于仓库根目录。临时目录在结束时删除，输出中的用户主目录写作 ~。
//
// -plugin-pkg 与 -plugin 用于在插件主体完成之前验证整条流程，例如 -plugin-pkg ./conformance/driver/stubplugin（驱动自带
// 的桩插件）。插件进程继承 runner 的环境变量，可用 STUB_FAULT 让桩插件注入故障。CI 与本地全量验证使用默认值。
//
// 退出码：0 全部通过；1 有步骤不通过（校验器自检、Manifest 校验、构建或驱动检查）；2 参数错误或无法准备运行环境（找不到
// go 命令、不在本仓库内、无法定位 SDK、驱动报告环境问题、运行被中断）。经 go run 运行时，go 命令把非 0 退出码一律报告为 1。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// 退出码。
const (
	exitPass  = 0
	exitFail  = 1
	exitUsage = 2
)

const (
	// modulePath 是本仓库的模块路径，用来确认 runner 在本仓库内运行。
	modulePath = "github.com/EasonZhu1997/prism-plugin-kiro"
	// sdkModule 是 Prism 插件 SDK 的模块路径，以 SDK go.mod 的声明为准。
	sdkModule = "github.com/Rokid-Prism/prism-plugin-sdk"

	defaultPluginPkg = "./cmd/kiro-adapter"
	validatorPkg     = "./conformance/validate_manifest"
	fakeCLIPkg       = "./conformance/fakeacp/cmd/fake-kiro-cli"
	driverPkg        = "./conformance/driver"
	manifestFile     = "pluginbridge-plugin.yaml"

	// SDK conformance/ 目录中的 schema 与自检样例。
	sdkSchema         = "manifest.schema.json"
	sdkValidFixture   = "manifest.valid.json"
	sdkInvalidFixture = "manifest.invalid-unknown-field.json"

	defaultTimeout = 3 * time.Minute
	// driverGrace 是驱动总时限之外留给它收尾（结束插件、写日志）的时间，超过后 runner 强制结束驱动。
	driverGrace = time.Minute
)

// errInterrupted 表示用户中断了运行（Ctrl+C）。
var errInterrupted = errors.New("运行被中断")

// setupError 表示参数或运行环境的问题（退出码 2）；其余错误表示检查不通过（退出码 1）。
type setupError struct{ msg string }

func (e *setupError) Error() string { return e.msg }

func setupf(format string, a ...any) error { return &setupError{msg: fmt.Sprintf(format, a...)} }

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run 解析参数并依次执行全部步骤，返回退出码。stdout 输出进度与结论；stderr 输出参数错误、准备阶段的错误与驱动的 stderr。
func run(args []string, stdout, stderr io.Writer) int {
	opt, code, ok := parseArgs(args, stderr)
	if !ok {
		return code
	}
	// Ctrl+C 时结束正在运行的子进程，删除临时目录后再退出。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	r := &runner{ctx: ctx, opt: opt, out: stdout, errOut: stderr, red: newRedactor()}
	return r.runAll()
}

// options 是命令行参数。
type options struct {
	pluginPkg string
	plugin    string
	timeout   time.Duration
}

// parseArgs 解析命令行参数；ok 为 false 时应以 code 退出（-h 为 0，参数错误为 2）。
func parseArgs(args []string, stderr io.Writer) (opt options, code int, ok bool) {
	fs := flag.NewFlagSet("runner", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opt.pluginPkg, "plugin-pkg", defaultPluginPkg, "要构建并验证的插件 Go 包（相对路径相对于仓库根目录），例如驱动自带的桩插件 ./conformance/driver/stubplugin")
	fs.StringVar(&opt.plugin, "plugin", "", "改为验证已构建的插件可执行文件（相对路径相对于仓库根目录，Windows 上可省略 .exe），不再构建插件；不能与 -plugin-pkg 同时指定")
	fs.DurationVar(&opt.timeout, "timeout", defaultTimeout, "传给驱动的总时限")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法：go run ./conformance/runner [-plugin-pkg <Go 包> | -plugin <插件可执行文件>] [-timeout 3m]")
		fmt.Fprintln(stderr, "在仓库根目录运行 prism-plugin-kiro 的一致性套件：自检 Manifest 校验器、严格校验 Manifest、构建插件、fake-kiro-cli 与驱动，再运行 stdio 一致性驱动。")
		fmt.Fprintln(stderr, "退出码：0 全部通过；1 有步骤不通过；2 参数错误或无法准备运行环境。")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return opt, exitPass, false
		}
		return opt, exitUsage, false
	}
	usage := func(format string, a ...any) (options, int, bool) {
		fmt.Fprintf(stderr, "runner：%s\n", fmt.Sprintf(format, a...))
		return opt, exitUsage, false
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	switch {
	case fs.NArg() > 0:
		return usage("不接受位置参数 %q", fs.Arg(0))
	case set["plugin"] && set["plugin-pkg"]:
		return usage("-plugin 与 -plugin-pkg 只能指定一个")
	case set["plugin"] && strings.TrimSpace(opt.plugin) == "":
		return usage("-plugin 不能为空")
	case strings.TrimSpace(opt.pluginPkg) == "":
		return usage("-plugin-pkg 不能为空")
	case opt.timeout <= 0:
		return usage("-timeout 必须大于 0")
	}
	return opt, exitPass, true
}

// runner 保存一次运行的状态。
type runner struct {
	ctx    context.Context
	opt    options
	out    io.Writer // 进度与结论
	errOut io.Writer // 准备阶段的错误与驱动的 stderr
	red    *redactor

	goTool string // go 命令的路径
	root   string // 仓库根目录
	tmp    string // 临时目录，存放本次构建的全部可执行文件

	sdkVersion     string // 锁定版本 SDK 的版本
	sdkConformance string // 锁定版本 SDK 的 conformance/ 目录

	validator, pluginBin, fakeCLI, driverBin string
}

func (r *runner) printf(format string, a ...any) {
	fmt.Fprintln(r.out, r.red.apply(fmt.Sprintf(format, a...)))
}

func (r *runner) eprintf(format string, a ...any) {
	fmt.Fprintln(r.errOut, r.red.apply(fmt.Sprintf(format, a...)))
}

// printIndented 逐行缩进输出子进程的输出，跳过空行。
func (r *runner) printIndented(out []byte) {
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimRight(line, "\r"); strings.TrimSpace(line) != "" {
			r.printf("      %s", line)
		}
	}
}

// runAll 准备运行环境并依次执行四个步骤；任一步骤失败即停止，输出中文原因并返回退出码。临时目录总在结束时删除。
func (r *runner) runAll() int {
	if err := r.prepare(); err != nil {
		r.eprintf("runner：无法开始一致性检查：%v", err)
		return exitUsage
	}
	defer r.cleanup()
	r.printf("prism-plugin-kiro 一致性套件（%s %s/%s）：插件 %s，驱动总时限 %s", runtime.Version(), runtime.GOOS, runtime.GOARCH, r.pluginLabel(), r.opt.timeout)
	r.printf("临时目录：%s（结束时删除）", r.tmp)
	steps := []struct {
		title string
		run   func() error
	}{
		{"自检 Manifest 校验器（SDK 样例）", r.stepSelfCheck},
		{"严格校验本插件 Manifest", r.stepManifest},
		{"构建插件、fake-kiro-cli 与驱动", r.stepBuild},
		{"运行 stdio 一致性驱动", r.stepDriver},
	}
	for i, s := range steps {
		r.printf("==> [%d/%d] %s", i+1, len(steps), s.title)
		start := time.Now()
		err := s.run()
		if err == nil && r.ctx.Err() != nil {
			err = errInterrupted
		}
		if err != nil {
			return r.fail(fmt.Sprintf("第 %d/%d 步（%s）", i+1, len(steps), s.title), err)
		}
		r.printf("    完成（%.1f 秒）", time.Since(start).Seconds())
	}
	verdict := "一致性套件通过：校验器自检、Manifest 严格校验、构建与驱动的全部检查均通过"
	if !r.isDefaultPlugin() {
		verdict += fmt.Sprintf("（注意：验证的插件是 %s，不是默认的 %s）", r.pluginLabel(), defaultPluginPkg)
	}
	r.printf("%s", verdict)
	return exitPass
}

// fail 输出失败的步骤与原因，返回退出码：环境问题与中断为 2，其余为 1。
func (r *runner) fail(step string, err error) int {
	if r.ctx.Err() != nil {
		err = errInterrupted
	}
	code, verdict := exitFail, "一致性套件不通过"
	var se *setupError
	if errors.Is(err, errInterrupted) || errors.As(err, &se) {
		code, verdict = exitUsage, "一致性套件无法完成"
	}
	r.printf("%s：%s：%v", verdict, step, err)
	return code
}

// pluginLabel 描述被验证的插件：已构建的可执行文件或要构建的 Go 包。
func (r *runner) pluginLabel() string {
	if r.opt.plugin != "" {
		return "已构建的 " + r.pluginBin
	}
	return r.opt.pluginPkg
}

// isDefaultPlugin 报告被验证的是否为默认的插件包 ./cmd/kiro-adapter。
func (r *runner) isDefaultPlugin() bool {
	pkg := strings.TrimPrefix(filepath.ToSlash(r.opt.pluginPkg), modulePath+"/")
	return r.opt.plugin == "" && path.Clean(pkg) == path.Clean(defaultPluginPkg)
}

// prepare 找到 go 命令与仓库根目录，确认 -plugin 指向的文件存在，并新建临时目录；返回的错误都属于环境问题。
func (r *runner) prepare() error {
	goTool, err := exec.LookPath("go")
	if err != nil {
		return fmt.Errorf("找不到 go 命令，请安装 Go 并把它加入 PATH：%v", err)
	}
	r.goTool = goTool
	if r.root, err = r.repoRoot(); err != nil {
		return err
	}
	if r.opt.plugin != "" {
		if r.pluginBin, err = r.resolvePlugin(r.opt.plugin); err != nil {
			return err
		}
	}
	tmp, err := os.MkdirTemp("", "prism-kiro-runner-")
	if err != nil {
		return fmt.Errorf("创建临时目录失败：%v", err)
	}
	// Windows 的 %TEMP% 常为 8.3 短路径，EvalSymlinks 把它展开为长路径。
	if real, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = real
	}
	r.tmp = tmp
	return nil
}

// cleanup 删除临时目录。Windows 上刚退出的进程可能仍占用可执行文件，失败时稍后重试。
func (r *runner) cleanup() {
	if r.tmp == "" {
		return
	}
	var err error
	for i := 0; i < 20; i++ {
		if err = os.RemoveAll(r.tmp); err == nil {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	r.printf("提示：未能删除临时目录 %s（%v），可稍后手动删除", r.tmp, err)
}

// goCmd 构造在仓库根目录（尚未确定时为当前目录）运行的 go 子命令。
func (r *runner) goCmd(args ...string) *exec.Cmd {
	cmd := exec.CommandContext(r.ctx, r.goTool, args...)
	cmd.Dir = r.root
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH)
	return cmd
}

// goOutput 运行 go 子命令并返回 stdout；失败时错误中带上 stderr。
func (r *runner) goOutput(args ...string) ([]byte, error) {
	cmd := r.goCmd(args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go %s 失败：%v：%s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// goModule 是 go list -m -json 输出中用到的字段。
type goModule struct {
	Path    string
	Version string
	Dir     string
}

// listModule 运行 go list -m -json [mod]，mod 为空时返回当前目录所在的主模块。
func (r *runner) listModule(mod ...string) (goModule, error) {
	var m goModule
	out, err := r.goOutput(append([]string{"list", "-m", "-json"}, mod...)...)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(out, &m); err != nil {
		return m, fmt.Errorf("无法解析 go list -m -json 的输出：%v", err)
	}
	return m, nil
}

// repoRoot 确认当前目录在本仓库内，并返回仓库根目录（主模块的目录）。
func (r *runner) repoRoot() (string, error) {
	m, err := r.listModule()
	if err != nil {
		return "", fmt.Errorf("无法确定当前目录所在的 Go 模块（请在 prism-plugin-kiro 仓库根目录运行）：%v", err)
	}
	if m.Path != modulePath || m.Dir == "" {
		return "", fmt.Errorf("当前目录所在的模块是 %q，不是 %s，请在 prism-plugin-kiro 仓库根目录运行", m.Path, modulePath)
	}
	return m.Dir, nil
}

// resolvePlugin 返回 -plugin 指向的可执行文件的绝对路径：相对路径相对于仓库根目录，Windows 上省略 .exe 时自动补上。
func (r *runner) resolvePlugin(p string) (string, error) {
	if !filepath.IsAbs(p) {
		p = filepath.Join(r.root, p)
	}
	info, err := os.Stat(p)
	if err != nil && runtime.GOOS == "windows" && filepath.Ext(p) == "" {
		if alt, altErr := os.Stat(p + ".exe"); altErr == nil {
			p, info, err = p+".exe", alt, nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("插件可执行文件不可用：%v", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("插件可执行文件不可用：%s 是目录", p)
	}
	return p, nil
}

// locateSDK 找到 go.mod 锁定版本的 SDK 在 Go 模块缓存中的目录（模块还没有下载时先按锁定版本下载），并确认其中有
// schema 与两个自检样例。
func (r *runner) locateSDK() error {
	m, err := r.listModule(sdkModule)
	if err == nil && m.Dir == "" {
		if _, err = r.goOutput("mod", "download", sdkModule); err == nil {
			if m, err = r.listModule(sdkModule); err == nil && m.Dir == "" {
				err = fmt.Errorf("下载后 go list 仍未给出 %s 的目录", sdkModule)
			}
		}
	}
	if err != nil {
		return setupf("无法定位 go.mod 锁定版本的 SDK：%v", err)
	}
	r.sdkVersion = m.Version
	r.sdkConformance = filepath.Join(m.Dir, "conformance")
	for _, name := range []string{sdkSchema, sdkValidFixture, sdkInvalidFixture} {
		if _, err := os.Stat(filepath.Join(r.sdkConformance, name)); err != nil {
			return setupf("锁定版本的 SDK（%s）缺少 conformance/%s", m.Version, name)
		}
	}
	return nil
}

// build 在仓库根目录用 go build 把 pkg 构建为 out；失败时输出 go build 的输出。
func (r *runner) build(what, pkg, out string) error {
	r.printf("    %s：go build %s → %s", what, pkg, filepath.Base(out))
	output, err := r.goCmd("build", "-o", out, pkg).CombinedOutput()
	if err != nil {
		r.printIndented(output)
		return fmt.Errorf("go build %s 失败（%v），输出见上方", pkg, err)
	}
	if info, err := os.Stat(out); err != nil || info.IsDir() {
		return fmt.Errorf("go build %s 没有生成可执行文件 %s（它是 main 包吗？）", pkg, filepath.Base(out))
	}
	return nil
}

// exeName 返回当前平台的可执行文件名（Windows 上带 .exe）。
func exeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// stepSelfCheck 定位锁定版本的 SDK、构建校验器，并用 SDK 的合法与非法样例自检校验器。
func (r *runner) stepSelfCheck() error {
	if err := r.locateSDK(); err != nil {
		return err
	}
	r.printf("    SDK：%s %s（Go 模块缓存）", sdkModule, r.sdkVersion)
	r.validator = filepath.Join(r.tmp, exeName("validate_manifest"))
	if err := r.build("校验器", validatorPkg, r.validator); err != nil {
		return err
	}
	return r.checkValidator(sdkValidFixture, sdkInvalidFixture)
}

// checkValidator 在 SDK 的 conformance/ 目录中运行校验器：valid 必须通过（退出码 0），invalid 必须被判为不符合 schema
// （退出码 1）。退出码 2 表示校验器没能完成校验，同样算自检失败，因为它不能证明校验器会拒绝不合法的 Manifest。
func (r *runner) checkValidator(valid, invalid string) error {
	code, out, err := r.validate(r.sdkConformance, sdkSchema, valid)
	if err != nil {
		return err
	}
	if code != exitPass {
		r.printf("    合法样例 %s：未通过（校验器退出码 %d）", valid, code)
		r.printIndented(out)
		return fmt.Errorf("校验器自检失败：SDK 的合法样例 %s 应当通过，校验器却以退出码 %d 结束", valid, code)
	}
	r.printf("    合法样例 %s：通过，符合预期", valid)
	r.printIndented(out)

	code, out, err = r.validate(r.sdkConformance, sdkSchema, invalid)
	if err != nil {
		return err
	}
	switch code {
	case exitFail:
		r.printf("    非法样例 %s：被拒绝，符合预期", invalid)
		r.printIndented(out)
		return nil
	case exitPass:
		r.printf("    非法样例 %s：通过了校验", invalid)
		r.printIndented(out)
		return fmt.Errorf("校验器自检失败：SDK 的非法样例 %s 应当被拒绝，校验器却判为通过，它的通过结果不可信", invalid)
	default:
		r.printf("    非法样例 %s：校验器没能完成校验（退出码 %d）", invalid, code)
		r.printIndented(out)
		return fmt.Errorf("校验器自检失败：校验器没能完成对非法样例 %s 的校验（退出码 %d），无法证明它会拒绝不合法的 Manifest", invalid, code)
	}
}

// validate 在 dir 中运行已构建的校验器（schema 与 target 可以是相对 dir 的路径），返回退出码与输出（校验器只写 stderr）。
func (r *runner) validate(dir, schema, target string) (int, []byte, error) {
	cmd := exec.CommandContext(r.ctx, r.validator, "-schema", schema, "-manifest", target)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return exitPass, out, nil
	case errors.As(err, &ee) && r.ctx.Err() == nil:
		return ee.ExitCode(), out, nil
	default:
		return 0, out, setupf("无法运行校验器：%v", err)
	}
}

// stepManifest 用 SDK 的 manifest.schema.json 严格校验本插件的 Manifest。
func (r *runner) stepManifest() error {
	code, out, err := r.validate(r.root, filepath.Join(r.sdkConformance, sdkSchema), manifestFile)
	if err != nil {
		return err
	}
	r.printIndented(out)
	switch code {
	case exitPass:
		return nil
	case exitFail:
		return fmt.Errorf("%s 不符合 SDK 的 %s，问题见上方校验器输出", manifestFile, sdkSchema)
	default:
		return fmt.Errorf("校验器没能完成对 %s 的校验（退出码 %d），原因见上方校验器输出", manifestFile, code)
	}
}

// stepBuild 把插件（指定 -plugin 时跳过）、fake-kiro-cli 与驱动构建到临时目录。
func (r *runner) stepBuild() error {
	if r.opt.plugin == "" {
		r.pluginBin = filepath.Join(r.tmp, exeName("prism-plugin-kiro"))
		if err := r.build("插件", r.opt.pluginPkg, r.pluginBin); err != nil {
			return err
		}
	} else {
		r.printf("    插件：使用已构建的 %s（-plugin），不构建", r.pluginBin)
	}
	r.fakeCLI = filepath.Join(r.tmp, exeName("fake-kiro-cli"))
	if err := r.build("fake-kiro-cli", fakeCLIPkg, r.fakeCLI); err != nil {
		return err
	}
	r.driverBin = filepath.Join(r.tmp, exeName("driver"))
	return r.build("驱动", driverPkg, r.driverBin)
}

// stepDriver 运行驱动，输出原样显示，并按驱动的退出码给出结论。驱动超过总时限加 driverGrace 仍未结束时强制结束它。
func (r *runner) stepDriver() error {
	ctx, cancel := context.WithTimeout(r.ctx, r.opt.timeout+driverGrace)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.driverBin, "-plugin", r.pluginBin, "-fake-cli", r.fakeCLI, "-timeout", r.opt.timeout.String())
	cmd.Dir = r.root
	cmd.Stdout, cmd.Stderr = r.out, r.errOut
	err := cmd.Run()
	if r.ctx.Err() != nil {
		return errInterrupted
	}
	if ctx.Err() != nil {
		return fmt.Errorf("驱动超过总时限 %s 后又过了 %s 仍未结束，已强制结束", r.opt.timeout, driverGrace)
	}
	code := exitPass
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return setupf("无法运行驱动：%v", err)
		}
		code = ee.ExitCode()
	}
	switch code {
	case exitPass:
		return nil
	case exitFail:
		return errors.New("驱动报告检查不通过（退出码 1），失败的步骤与原因见上方驱动输出")
	case exitUsage:
		return setupf("驱动无法准备运行环境或参数有误（退出码 2），原因见上方驱动输出")
	default:
		return fmt.Errorf("驱动异常结束（退出码 %d），输出见上方", code)
	}
}
