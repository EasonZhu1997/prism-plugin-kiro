// kiro-adapter 是 prism-plugin-kiro 插件的可执行入口（任务 27.1；设计 High-Level Topology、ACP Process Lifecycle 与
// Concurrency Model；需求 4.12、6.4、6.6、20.1）。Prism Hub 以子进程方式启动它（不带参数，工作目录为插件安装目录），
// 在 stdin/stdout 上讲 PluginBridge v4。
//
// 启动顺序：
//
//  1. 建立写 stderr 的中文日志，文本经 internal/redact 脱敏（需求 20.1）。stdout 只写 PluginBridge 消息（需求 6.4）。
//  2. 检查 PRISM_PLUGIN_PROTOCOL_VERSION：已设置且不是 "4" 时在 stderr 输出中文错误，以退出码 1 结束（需求 6.6）。判断
//     直接调用 SDK 的 CheckProtocolVersion（去掉首尾空白后为空视为未设置）；bridgeserver.Server.Run 不做这项检查。
//  3. 装配：Locator → VersionChecker → Supervisor（initialize 的 clientInfo.version 为插件版本，kiro-cli 的工作目录见
//     kiroWorkDir）→ ACPClient → SessionManager（必须在任何 session/new 或 session/load 之前构造，需求 4.4）→
//     Supervisor.OnExit 接 SessionManager.ProcessExited → adapter.New → bridgeserver.Server。
//  4. 运行服务端，直到 stdin 关闭或收到 SIGINT、SIGTERM。两种情形走同一个关闭流程：bridgeserver 调用一次
//     Adapter.Close（对每个 Active_Turn 发 session/cancel、对每个 Loaded_Session 发 session/close，并在 5 秒内结束
//     kiro-cli，需求 4.12），Run 返回后入口再调用一次 Supervisor.Close，保证插件退出前 kiro-cli 已经结束。正常结束的
//     退出码为 0。
package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/adapter"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// envProtocolVersion 是 Hub 启动插件时传入的 PluginBridge 协议版本（需求 6.6）。
const envProtocolVersion = "PRISM_PLUGIN_PROTOCOL_VERSION"

// 退出码。
const (
	exitOK    = 0 // stdin 关闭或收到退出信号后正常结束
	exitError = 1 // 协议版本不匹配，或服务端因读取 stdin 出错而停止
)

// 日志消息。
const (
	msgProtocolMismatch redact.Message = "Hub 要求的 PluginBridge 协议版本与插件实现的版本不一致，插件无法启动：请把 Prism Hub 与 Kiro 插件更新到相互匹配的版本"
	msgStarted          redact.Message = "Kiro 插件已启动"
	msgNoHomeDir        redact.Message = "无法把用户主目录用作 Kiro CLI 的工作目录，改为沿用插件的工作目录"
	msgSignal           redact.Message = "收到退出信号，开始关闭插件"
	msgServeFailed      redact.Message = "PluginBridge 服务端出错，插件退出"
	msgExited           redact.Message = "Kiro 插件已退出"
)

func main() {
	os.Exit(run(os.Stdin, os.Stdout, os.Stderr))
}

// run 运行插件直到 stdin 关闭或收到退出信号，返回进程退出码。stdout 只写 PluginBridge 消息，日志全部写 stderr。
func run(stdin io.Reader, stdout, stderr io.Writer) int {
	red := redact.Default()
	log := redact.NewLogger(stderr, red)

	if err := pluginbridge.CheckProtocolVersion(); err != nil {
		log.Error(msgProtocolMismatch,
			redact.String("hub_protocol_version", strings.TrimSpace(os.Getenv(envProtocolVersion))),
			redact.String("plugin_protocol_version", pluginbridge.ProtocolVersion))
		return exitError
	}

	ctx, stop := shutdownOnSignal(log)
	defer stop()

	workDir := kiroWorkDir(log)
	clock := kiro.SystemClock()
	locator := kiro.NewLocator(kiro.LocatorConfig{Redactor: red, Logger: log})
	version := kiro.NewVersionChecker(kiro.VersionCheckerConfig{Redactor: red, Logger: log})
	sup := kiro.NewSupervisor(kiro.SupervisorConfig{
		Locator:       locator,
		Version:       version,
		ClientVersion: adapter.PluginVersion,
		Clock:         clock,
		Logger:        log,
		Redactor:      red,
		Dir:           workDir,
	})
	client := kiro.NewACPClient(sup, kiro.ClientOptions{Logger: log})
	// SessionManager 在构造时注册 session/update 与 session/request_permission 的回调（需求 4.4）。此时还没有处理任何
	// Hub 请求，Supervisor 也还没有启动 kiro-cli（第一次 probe 或需要 Kiro CLI 的请求才启动），因此回调总在首个
	// session/new 或 session/load 之前就位。
	sessions := kiro.NewSessionManager(kiro.SessionManagerConfig{Client: client, Logger: log, Now: clock.Now})
	// 进程退出时清空该进程上打开的会话与使用计数；回调在下一个进程启动之前返回，状态不会与新进程混淆。
	cancelExitHook := sup.OnExit(func(kiro.ProcessExit) { sessions.ProcessExited() })
	defer cancelExitHook()
	a := adapter.New(adapter.Config{
		Client:       client,
		Sessions:     sessions,
		Prober:       sup,
		CloseProcess: sup.Close,
		Clock:        clock,
		Logger:       log,
		Redactor:     red,
	})
	server := &bridgeserver.Server{Adapter: a, In: stdin, Out: stdout, Logger: log, Redactor: red}

	log.Info(msgStarted,
		redact.String("version", adapter.PluginVersion),
		redact.String("protocol_version", pluginbridge.ProtocolVersion),
		redact.String("kiro_dir", workDir))
	err := server.Run(ctx)
	// Run 返回之前已经调用过 Adapter.Close，其中的 Supervisor.Close 在 5 秒内结束 kiro-cli。adapter.close 的期限先到时，
	// Supervisor.Close 仍在后台进行；它只执行一次，这里的调用会等它完成，保证强制结束 kiro-cli 也在插件退出之前完成。
	// 结束进程的错误已由 Supervisor 与 Adapter 记录。
	_ = sup.Close()
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Error(msgServeFailed, redact.Err(err), redact.Int("exit_code", exitError))
		return exitError
	}
	log.Info(msgExited, redact.Int("exit_code", exitOK))
	return exitOK
}

// shutdownOnSignal 返回收到 SIGINT 或 SIGTERM 时取消的 ctx，以及停止接收信号的 stop。bridgeserver 在 ctx 取消时与 stdin
// 关闭时走同一个关闭流程。收到第一个信号后恢复默认处理：关闭流程卡住时，再收到信号就按默认方式结束进程（kiro-cli 随之
// 读到 stdin 的 EOF 后退出，Windows 上另由 Job Object 结束，需求 4.13）。
func shutdownOnSignal(log *redact.Logger) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case sig := <-sigs:
			signal.Stop(sigs)
			log.Info(msgSignal, redact.String("signal", sig.String()))
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		signal.Stop(sigs)
		cancel()
	}
}

// kiroWorkDir 返回 kiro-cli 的工作目录（SupervisorConfig.Dir）：用户主目录。取不到用户主目录，或它不是已存在的目录时，
// 记录一条日志并返回空串，kiro-cli 沿用插件的工作目录。会话的工作目录由 session/new 与 session/load 的 cwd 决定，
// 与这里无关。
//
// 不沿用插件的工作目录：Hub 从插件安装目录启动插件，安装目录会随插件升级被替换，而 Windows 上其他进程正在使用的工作
// 目录无法删除或改名。按 Kiro 的文档，V3 会话启动时会扫描工作区的 .kiro/agents 并自动升级其中的 V2 agent 配置，项目级
// 的 .kiro 配置（MCP 服务器、hooks 等）也按工作区查找；进程的工作目录可能被当作工作区，因此不应是插件目录或任何项目。
//
// 选用户主目录而不选系统临时目录：主目录只属于当前用户，其中的 .kiro 就是 Kiro 的全局配置目录，即使被当作工作区也只会
// 读到全局配置，不引入新的配置来源；Linux 的 /tmp 由所有用户共享，其他用户可以预先在其中放置 .kiro 配置。
func kiroWorkDir(log *redact.Logger) string {
	home, err := os.UserHomeDir()
	if err == nil && !filepath.IsAbs(home) {
		err = errors.New("用户主目录不是绝对路径")
	}
	if err == nil {
		var info os.FileInfo
		if info, err = os.Stat(home); err == nil && !info.IsDir() {
			err = errors.New("用户主目录不是目录")
		}
	}
	if err != nil {
		log.Warn(msgNoHomeDir, redact.Err(err))
		return ""
	}
	return home
}
