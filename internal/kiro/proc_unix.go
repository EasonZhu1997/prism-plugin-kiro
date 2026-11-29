//go:build unix

package kiro

// 本文件是 Unix（Linux、macOS 等）上的孤儿防护（任务 14.2；需求 4.12、4.13；设计 ACP Process Lifecycle 的
// “关闭与孤儿防护”），在 init 中替换 proc_hook.go 的 procConfigure 与 procAdopt：
//
//   - stdin：插件独占 kiro-cli 的 stdin。Supervisor.spawn 用 cmd.StdinPipe 建立管道，写端只在插件进程中，并带有
//     close-on-exec 标志，不会被插件启动的其他进程继承。插件进程结束（包括被 SIGKILL）时内核关闭写端，kiro-cli
//     读到 EOF 后自行退出：插件被强制结束后 kiro-cli 的退出靠的就是这一点（需求 4.13）。
//   - 进程组：kiro-cli 使用独立进程组（Setpgid，进程组号等于它的 pid），它启动的子孙进程默认留在同一组中，插件可以
//     一次向整组发信号。终端中的 Ctrl+C（发给前台进程组的 SIGINT）也只到达插件，由插件按需求 4.12 关闭 kiro-cli。
//
// 句柄的方法（Supervisor 的调用时机见 proc_hook.go）：
//
//   - Interrupt 向进程组发 SIGTERM，请求 kiro-cli 及其子孙进程退出。
//   - Kill 向进程组发 SIGKILL；失败时退回只结束 kiro-cli 本身，并返回错误。
//   - Release 在 kiro-cli 退出之后向进程组发 SIGKILL，结束残留的子孙进程；之后 Interrupt 与 Kill 不做任何事。组中
//     还有进程时进程组号不会分配给新进程；组已经为空时信号返回 ESRCH，被忽略（Linux 与 macOS 顺序分配进程号，用完
//     整个号段才会复用，Release 紧跟在 kiro-cli 退出之后，不会误伤其他进程组）。

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

func init() {
	procConfigure = procUnixConfigure
	procAdopt = procUnixAdopt
}

// procUnixConfigure 在 cmd.Start 之前让 kiro-cli 使用独立进程组（Pgid 为 0：进程组号等于 kiro-cli 的 pid），保留
// 已有的其他设置。
func procUnixConfigure(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.SysProcAttr.Pgid = 0
}

// procUnixAdopt 返回向 kiro-cli 的进程组发信号的句柄。cmd.Start 成功说明子进程中的 setpgid 已经成功。
func procUnixAdopt(cmd *exec.Cmd) (procHandle, error) {
	if cmd.Process == nil {
		return nil, errors.New("kiro-cli 进程尚未启动")
	}
	if a := cmd.SysProcAttr; a == nil || !a.Setpgid || a.Pgid != 0 {
		return nil, errors.New("kiro-cli 没有使用独立进程组，只能结束它本身")
	}
	return &procGroupHandle{cmd: cmd, pgid: cmd.Process.Pid}, nil
}

// procGroupHandle 是使用独立进程组的 kiro-cli 进程（实现 procHandle）。mu 保护 released。
type procGroupHandle struct {
	cmd      *exec.Cmd
	pgid     int
	mu       sync.Mutex
	released bool
}

// procMsgInterruptTerm 是进程组句柄在关闭期限的 2/5 处记录的日志：Interrupt 向 kiro-cli 的进程组发 SIGTERM。
const procMsgInterruptTerm redact.Message = "关闭 stdin 后 Kiro CLI 仍未退出，向它的进程组发送 SIGTERM"

// Interrupt 向进程组发 SIGTERM。
func (h *procGroupHandle) Interrupt() error { return h.signal(unix.SIGTERM) }

// InterruptMessage 说明 Interrupt 向进程组发 SIGTERM。
func (*procGroupHandle) InterruptMessage() redact.Message { return procMsgInterruptTerm }

// Kill 向进程组发 SIGKILL；失败时退回只结束 kiro-cli 本身。
func (h *procGroupHandle) Kill() error {
	err := h.signal(unix.SIGKILL)
	if err == nil {
		return nil
	}
	if kerr := newProcBasicHandle(h.cmd).Kill(); kerr != nil {
		return fmt.Errorf("%v；结束 kiro-cli 本身也失败：%w", err, kerr)
	}
	return fmt.Errorf("%w，只结束了 kiro-cli 本身", err)
}

// Release 向进程组发 SIGKILL，结束 kiro-cli 退出后残留的子孙进程；之后 Interrupt 与 Kill 不再发信号。
func (h *procGroupHandle) Release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return
	}
	h.released = true
	_ = unix.Kill(-h.pgid, unix.SIGKILL)
}

// signal 向进程组发 sig。组中已经没有进程（ESRCH）或句柄已经释放时不做任何事。
func (h *procGroupHandle) signal(sig syscall.Signal) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return nil
	}
	if err := unix.Kill(-h.pgid, sig); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("向 kiro-cli 的进程组发送 %s 失败：%w", unix.SignalName(sig), err)
	}
	return nil
}
