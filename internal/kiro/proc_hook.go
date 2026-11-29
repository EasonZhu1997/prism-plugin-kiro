package kiro

// 本文件定义 Supervisor 启动 kiro-cli 时的平台钩子（任务 14.1 留给任务 14.2 的孤儿防护，需求 4.13）。
//
// 默认实现不做任何平台相关的处理：优雅关闭靠关闭 kiro-cli 的 stdin（插件独占它，插件进程结束时管道随之关闭，
// kiro-cli 读到 EOF 后退出），强制结束只结束 kiro-cli 进程本身。任务 14.2 在 proc_windows.go 与 proc_unix.go
// 的 init 中替换 procConfigure 与 procAdopt 即可，不需要修改本文件与 supervisor.go：
//
//   - Windows：procConfigure 可以设置创建标志（例如 CREATE_NO_WINDOW，避免 Hub 以无控制台方式启动插件时
//     弹出控制台窗口）；procAdopt 把进程加入设置了 kill-on-close 的 Job Object，Kill 结束整个 Job，
//     Release 关闭 Job 句柄。
//   - Unix：procConfigure 设置 SysProcAttr.Setpgid 让 kiro-cli 使用独立进程组；procAdopt 返回的句柄在
//     Interrupt 时向进程组发 SIGTERM，Kill 时发 SIGKILL，Release 时清理进程组中残留的进程。

import (
	"errors"
	"os"
	"os/exec"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// procMsgInterruptWait 是 Interrupt 不做任何事的兜底句柄在关闭期限的 2/5 处记录的日志：继续等待 kiro-cli 读到 stdin
// 的 EOF 后退出，到期限的 4/5 仍未退出时强制结束。
const procMsgInterruptWait redact.Message = "关闭 stdin 后 Kiro CLI 仍未退出，继续等待，超时后强制结束"

// procHandle 是 procAdopt 接管的 kiro-cli 进程。Supervisor 在同一个进程上只调用 Release 一次，
// 其余方法可能被并发或重复调用，实现必须容忍进程已经退出。
type procHandle interface {
	// Interrupt 请求进程优雅退出。Supervisor 在关闭 stdin 之后、进程仍未退出时调用一次（关闭期限的 2/5 处）。
	Interrupt() error
	// InterruptMessage 返回 Supervisor 调用 Interrupt 之前记录的日志消息，说明这个句柄的 Interrupt 实际做什么（各平台
	// 不同：Unix 上向进程组发 SIGTERM，Windows 上不做任何事），让日志与实际一致。
	InterruptMessage() redact.Message
	// Kill 立即结束进程（以及它的进程组或 Job）。在初始化超时、initialize 出错，以及关闭期限的 4/5 处
	// 进程仍未退出时调用。
	Kill() error
	// Release 在进程退出（cmd.Wait 返回）之后调用一次，释放平台资源，并可以结束残留的子孙进程。
	Release()
}

var (
	// procConfigure 在 cmd.Start 之前调用，可以修改 cmd（例如 SysProcAttr）。默认不做任何事。
	procConfigure func(cmd *exec.Cmd) = procDefaultConfigure
	// procAdopt 在 cmd.Start 成功之后调用，接管新进程并返回它的句柄。返回错误时 Supervisor 记录一条中文
	// 警告并继续运行；句柄为 nil 时改用 newProcBasicHandle(cmd)。默认返回 newProcBasicHandle(cmd)。
	procAdopt func(cmd *exec.Cmd) (procHandle, error) = procDefaultAdopt
)

// procDefaultConfigure 是 procConfigure 的默认实现：不修改 cmd。
func procDefaultConfigure(*exec.Cmd) {}

// procDefaultAdopt 是 procAdopt 的默认实现：返回只结束进程本身的句柄。
func procDefaultAdopt(cmd *exec.Cmd) (procHandle, error) { return newProcBasicHandle(cmd), nil }

// newProcBasicHandle 返回只作用于 kiro-cli 进程本身的句柄：Interrupt 与 Release 不做任何事，Kill 调用
// cmd.Process.Kill。平台钩子无法接管进程时也用它兜底。
func newProcBasicHandle(cmd *exec.Cmd) procHandle { return procBasicHandle{cmd: cmd} }

type procBasicHandle struct{ cmd *exec.Cmd }

func (procBasicHandle) Interrupt() error { return nil }

func (procBasicHandle) InterruptMessage() redact.Message { return procMsgInterruptWait }

func (h procBasicHandle) Kill() error {
	if h.cmd == nil || h.cmd.Process == nil {
		return nil
	}
	if err := h.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

func (procBasicHandle) Release() {}
