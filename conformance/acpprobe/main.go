// acpprobe 探测真实 kiro-cli（acp --agent-engine=v3）的 ACP 线上形状，结果供 docs/CONTRACT.md
// 与 Fake_ACP_Agent 的夹具使用。
//
// 用法：
//
//	go run ./conformance/acpprobe [-kiro <kiro-cli 路径>] [-out <输出目录>] [-no-prompt] [-prompts approval,cancel,image] [-max-prompts 3]
//	go run ./conformance/acpprobe sanitize -in <探针输出目录> -fixtures conformance/fakeacp/testdata [-check docs/CONTRACT.md]
//
// 探针只用标准库，自带换行分隔的 JSON-RPC 2.0 循环，不依赖 internal/kiro，避免与插件实现犯同样的错。
// 它只操作自己在系统临时目录新建的一次性项目里创建的会话，session/list 只读。整个探针至多发送
// 3 个 prompt（-max-prompts 可以把上限再调低），都发往会话 A，内容固定且无害：
//
//   - approval：先把会话 A 的 autopilot 设为 off，再让 agent 在一次性项目目录执行 echo hello，
//     触发 session/request_permission；审批待处理期间第二个进程加载同一会话、以 _session/steer/clear
//     探测会话占用、关闭并退出，持有会话的进程再调用一次 _session/steer（短文本），之后以一次性允许回复，
//     等待 Turn 结束。
//   - cancel：要求输出长文本，收到首个 agent_message_chunk 后发送 session/cancel。
//   - image：附带探针生成的 8x8 纯红 PNG，问图片的颜色（前两个 prompt 都正常结束时才发送）。
//   - reply（需在 -prompts 中显式指定）：不用工具的最小 prompt，为带 beforeMessageId 游标的历史
//     读取准备完成的 Turn。
//   - conflict（需显式指定）：会话 A 被 p1 持有时，p2 加载 A 并发 prompt，预期以
//     SessionHeldElsewhereError 被拒绝；万一被接受，收到首条输出就发送 session/cancel。
//
// 不发 prompt 的步骤包括：会话 B 的 _meta.kiro 选择与模型切换、会话 E 的 _meta.kiro.effortLevel（B 的模型
// 公布了推理强度时）、完成 Turn 后的历史与分页、重命名、模式切换、空闲会话的占用与 session/close（用需要
// 写入租约的 _session/steer/clear 判断占用归属，不产生 Turn）、在全新进程中不加载会话就读取历史、重命名
// 与删除，以及重新加载时的回放。结束时删除探针创建的全部会话与一次性项目目录，并确认探针启动的 kiro-cli
// 进程及其子孙进程都已退出。
//
// 原始协议帧、stderr 与结构化记录写入仓库之外的输出目录；sanitize 子命令把这些记录脱敏后写成夹具，
// 并检查夹具与指定文件中不含会话 ID、标题、本机路径、邮箱与令牌等隐私数据。
//
// initialize 之后的请求返回认证错误时，探针立即停止并以退出码 3 结束：需要用户在自己的终端运行
// kiro-cli login，探针不代为登录，也不读取登录凭据。返回额度用尽错误时，探针不再发送 prompt，
// 只做清理，并以退出码 4 结束。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// 探针以该名称与版本出现在 initialize 的 clientInfo 中。
const (
	probeClientName    = "prism-plugin-kiro"
	probeClientVersion = "0.0.0-acpprobe"
)

// 退出码。
const (
	exitOK           = 0
	exitFailed       = 1
	exitUsage        = 2
	exitAuthRequired = 3
	exitQuota        = 4
)

type config struct {
	kiroPath   string
	outDir     string
	noPrompt   bool
	prompts    map[string]bool
	maxPrompts int // 本次授权的 prompt 上限，不超过 maxPrompts
	deadline   time.Duration
}

// parsePrompts 解析 -prompts 参数（逗号分隔的 approval、cancel、image）。
func parsePrompts(v string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, part := range strings.Split(v, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if !slicesContain(promptNames, name) {
			return nil, fmt.Errorf("-prompts 中的 %q 无效，可选值为 %s", name, strings.Join(promptNames, "、"))
		}
		out[name] = true
	}
	return out, nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "sanitize" {
		os.Exit(runSanitize(os.Args[2:]))
	}
	os.Exit(runProbe(os.Args[1:]))
}

func runProbe(args []string) int {
	fs := flag.NewFlagSet("acpprobe", flag.ContinueOnError)
	var cfg config
	fs.StringVar(&cfg.kiroPath, "kiro", "", "kiro-cli 可执行文件路径；留空时依次查找 PRISM_KIRO_CLI、PATH 与平台默认位置")
	fs.StringVar(&cfg.outDir, "out", "", "原始帧与日志的输出目录，必须在仓库之外；默认为系统临时目录下的 prism-kiro-delivery/acpprobe-<时间戳>")
	fs.BoolVar(&cfg.noPrompt, "no-prompt", false, "不发送 prompt，只探测其余方法（用于演练）")
	promptList := fs.String("prompts", strings.Join(defaultPrompts, ","), "要发送的 prompt 场景，逗号分隔，可选 "+strings.Join(promptNames, "、")+"；整个探针至多发送 -max-prompts 个 prompt")
	fs.IntVar(&cfg.maxPrompts, "max-prompts", maxPrompts, fmt.Sprintf("整个探针至多发送的 prompt 数（1 到 %d），按本次授权的额度设置；超出的场景会被跳过", maxPrompts))
	fs.DurationVar(&cfg.deadline, "deadline", 30*time.Minute, "探针的最长运行时间，到期后结束全部 kiro-cli 进程并清理")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if cfg.maxPrompts < 1 || cfg.maxPrompts > maxPrompts {
		say("错误：-max-prompts 必须在 1 到 %d 之间", maxPrompts)
		return exitUsage
	}
	prompts, err := parsePrompts(*promptList)
	if err != nil {
		say("错误：%v", err)
		return exitUsage
	}
	cfg.prompts = prompts
	if !cfg.noPrompt && len(prompts) > cfg.maxPrompts {
		say("注意：选择了 %d 个 prompt 场景，超过 -max-prompts（%d）的场景会被跳过", len(prompts), cfg.maxPrompts)
	}

	kiroPath, err := resolveKiro(cfg.kiroPath)
	if err != nil {
		say("错误：%v", err)
		return exitUsage
	}
	cfg.kiroPath = kiroPath

	if cfg.outDir == "" {
		cfg.outDir = filepath.Join(os.TempDir(), "prism-kiro-delivery", "acpprobe-"+time.Now().Format("20060102-150405"))
	}
	outAbs, err := filepath.Abs(cfg.outDir)
	if err != nil {
		say("错误：无法解析输出目录：%v", err)
		return exitUsage
	}
	cfg.outDir = outAbs
	if root, ok := findRepoRoot(); ok && isWithin(root, cfg.outDir) {
		say("错误：输出目录位于仓库之内，原始协议帧可能含隐私数据，请改用仓库之外的目录")
		return exitUsage
	}

	rec, err := newRecorder(cfg.outDir)
	if err != nil {
		say("错误：无法创建输出目录：%v", err)
		return exitFailed
	}
	defer rec.close()
	say("输出目录：%s", tildeHome(cfg.outDir))

	rec.find("probe.config", map[string]any{"noPrompt": cfg.noPrompt, "prompts": sortedKeys(cfg.prompts), "maxPrompts": cfg.maxPrompts})

	// 记录 CLI 版本与自动升级 V2 agent 配置的设置（只读查询，不修改设置）。
	rec.find("kiro.version", runQuick(kiroPath, "--version"))
	rec.find("kiro.setting.chat.enableAutoAgentUpgrade", runQuick(kiroPath, "settings", "chat.enableAutoAgentUpgrade"))

	projDir, err := os.MkdirTemp("", "prism-acpprobe-")
	if err != nil {
		say("错误：无法创建一次性项目目录：%v", err)
		return exitFailed
	}
	if abs, err := filepath.Abs(projDir); err == nil {
		projDir = abs
	}
	say("一次性项目目录已创建（结束时删除）")

	s := newScenario(cfg, rec, projDir)

	ctx, cancel := context.WithTimeout(context.Background(), cfg.deadline)
	defer cancel()
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	watchdogDone := make(chan struct{})
	go func() {
		defer close(watchdogDone)
		<-ctx.Done()
		if !s.finished() {
			say("探针到期或被中断，正在结束全部 kiro-cli 进程")
			s.killAll()
		}
	}()

	runErr := s.run(ctx)
	if runErr != nil {
		say("探针提前结束：%s", s.redactConsole(runErr.Error()))
		rec.find("probe.error", s.redactConsole(runErr.Error()))
	}
	s.markFinished()
	cancel()
	<-watchdogDone

	// 清理不受探针期限约束，单独给 5 分钟。
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cleanupCancel()
	s.cleanup(cleanupCtx)

	rec.find("probe.promptsSent", s.promptsSent)
	if err := rec.writeOutputs(s.privateMarkers()); err != nil {
		say("错误：写出探针记录失败：%v", err)
		return exitFailed
	}
	say("探针记录已写入输出目录")

	say("共发送 %d 个 prompt", s.promptsSent)
	switch {
	case errors.Is(runErr, errAuthRequired):
		say("kiro-cli 报告需要认证：请在自己的终端运行 kiro-cli login，完成后再重新运行探针")
		return exitAuthRequired
	case errors.Is(runErr, errQuota):
		say("kiro-cli 报告账户用量已达上限：探针已停止后续步骤并完成清理")
		return exitQuota
	case runErr != nil:
		return exitFailed
	case len(s.leftovers()) > 0:
		say("警告：仍有探针创建的会话未确认删除，请查看输出目录中的 findings.json")
		return exitFailed
	}
	return exitOK
}

// resolveKiro 依次检查 -kiro 参数、PRISM_KIRO_CLI、PATH 与平台默认安装位置。
func resolveKiro(flagPath string) (string, error) {
	check := func(p string) (string, error) {
		info, err := os.Stat(p)
		if err != nil {
			return "", fmt.Errorf("指定的 kiro-cli 不存在或不可访问：%w", err)
		}
		if info.IsDir() {
			return "", errors.New("指定的 kiro-cli 路径是目录")
		}
		return p, nil
	}
	if flagPath != "" {
		return check(flagPath)
	}
	if v := strings.TrimSpace(os.Getenv("PRISM_KIRO_CLI")); v != "" {
		return check(v)
	}
	if p, err := exec.LookPath("kiro-cli"); err == nil {
		return p, nil
	}
	var def string
	if runtime.GOOS == "windows" {
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			def = filepath.Join(la, "Kiro-Cli", "kiro-cli.exe")
		}
	} else if home, err := os.UserHomeDir(); err == nil {
		def = filepath.Join(home, ".local", "bin", "kiro-cli")
	}
	if def != "" {
		if _, err := os.Stat(def); err == nil {
			return def, nil
		}
	}
	return "", errors.New("找不到 kiro-cli：请用 -kiro 参数或 PRISM_KIRO_CLI 环境变量指定路径")
}

// runQuick 运行一条很快结束的只读 kiro-cli 子命令，返回脱敏前的输出摘要（只进输出目录）。
func runQuick(kiroPath string, args ...string) map[string]any {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, kiroPath, args...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	start := time.Now()
	err := cmd.Run()
	out := map[string]any{
		"args":      args,
		"stdout":    strings.TrimSpace(stdout.String()),
		"stderr":    strings.TrimSpace(stderr.String()),
		"elapsedMs": time.Since(start).Milliseconds(),
	}
	if err != nil {
		out["error"] = err.Error()
	}
	return out
}

// findRepoRoot 从当前目录向上查找含 go.mod 的目录，作为仓库根目录。
func findRepoRoot() (string, bool) {
	dir, err := os.Getwd()
	if err != nil {
		return "", false
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// isWithin 判断 target 是否位于 root 之内（Windows 上不区分大小写）。
func isWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// say 向 stdout 输出一行中文进度。进度里不写会话标题与正文，本机路径中的家目录写作 ~。
func say(format string, args ...any) {
	fmt.Fprintf(os.Stdout, "[acpprobe %s] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// tildeHome 把路径开头的系统临时目录写作 <临时目录>、用户主目录写作 ~，只用于控制台输出。
func tildeHome(p string) string {
	hasPrefixFold := func(s, prefix string) bool {
		return prefix != "" && len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
	}
	if tmp := os.TempDir(); hasPrefixFold(p, tmp) {
		return "<临时目录>" + p[len(tmp):]
	}
	if home, err := os.UserHomeDir(); err == nil && hasPrefixFold(p, home) {
		return "~" + p[len(home):]
	}
	return p
}
