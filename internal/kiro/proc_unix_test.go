//go:build unix

package kiro

// 本文件是 Unix 上孤儿防护的测试（任务 14.2），以及 proc_orphan_test.go 用到的平台相关部分：按 pid 轮询进程是否
// 还在，已经退出但尚未被回收的僵尸进程算作已退出。

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// 覆盖：需求 4.13（插件进程被强制结束后 10 秒内 kiro-cli 结束。Unix 上插件独占 kiro-cli 的 stdin：插件被 SIGKILL
// 之后内核关闭管道，kiro-cli 读到 EOF 后以退出码 0 自行退出）；kiro-cli 使用独立进程组
func TestProcUnixStdinEOFEndsOrphanedCLI(t *testing.T) {
	records := filepath.Join(t.TempDir(), "records")
	plugin := procTestStartPlugin(t, &fakeacp.Scenario{Quiet: true}, records)
	pid := plugin.cliPID
	cli := procTestWatch(t, pid)
	if pgid, err := unix.Getpgid(pid); err != nil || pgid != pid {
		t.Errorf("kiro-cli 的进程组 = %d（%v），期望独立的进程组 %d", pgid, err, pid)
	}
	killed := time.Now()
	plugin.kill()
	if !cli.waitExit(procTestOrphanDeadline - time.Since(killed)) {
		t.Fatalf("插件被强制结束后 %v 内 kiro-cli（pid %d）没有退出", procTestOrphanDeadline, pid)
	}
	t.Logf("插件被强制结束 %v 之后 kiro-cli 退出", time.Since(killed).Round(time.Millisecond))
	exits := procTestRecords(t, records).Exits()
	if len(exits) != 1 || exits[0].ExitCode == nil || *exits[0].ExitCode != 0 {
		t.Errorf("kiro-cli 应在读到 stdin 的 EOF 后以退出码 0 自行退出：%+v", exits)
	}
}

// procTestProcess 是测试观察的进程。
type procTestProcess struct {
	pid    int
	exited bool
}

// procTestWatch 开始观察进程 pid。测试结束时进程仍在运行就结束它。
func procTestWatch(t *testing.T, pid int) *procTestProcess {
	t.Helper()
	p := &procTestProcess{pid: pid}
	t.Cleanup(func() {
		if !p.exited && procTestAlive(pid) {
			_ = unix.Kill(pid, unix.SIGKILL)
		}
	})
	return p
}

// waitExit 在 d 内等待进程退出，返回它是否已经退出。
func (p *procTestProcess) waitExit(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if !procTestAlive(p.pid) {
			p.exited = true
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// procTestAlive 报告进程 pid 是否还在运行。孤儿进程退出后由 init（或 subreaper）回收，容器中的 init 不一定及时
// 回收，因此 Linux 上另读 /proc 排除僵尸进程；macOS 上孤儿进程由 launchd 立即回收。
func procTestAlive(pid int) bool {
	if err := unix.Kill(pid, 0); err != nil {
		return !errors.Is(err, unix.ESRCH) // EPERM：进程存在，但不属于当前用户
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	// 格式为“pid (comm) state …”，comm 可能含括号，取最后一个右括号之后的状态字符。
	if i := bytes.LastIndexByte(stat, ')'); i >= 0 && i+2 < len(stat) {
		switch stat[i+2] {
		case 'Z', 'X':
			return false
		}
	}
	return true
}

// procTestWantPlatformHandle 断言 kiro-cli 由进程组句柄接管，而不是只结束进程本身的兜底句柄。
func procTestWantPlatformHandle(t *testing.T, h procHandle) {
	t.Helper()
	if _, ok := h.(*procGroupHandle); !ok {
		t.Fatalf("kiro-cli 应由进程组句柄接管，实际 %T", h)
	}
}

// procTestWantClosedBy 断言 Close 在 Unix 上经 Interrupt 向进程组发 SIGTERM 结束了 kiro-cli（日志如实说明发送了
// SIGTERM），没有用到 Kill。
func procTestWantClosedBy(t *testing.T, r *supTestRig, p *supProc) {
	t.Helper()
	ws, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Errorf("kiro-cli 应被 SIGTERM 结束，实际 %v", p.cmd.ProcessState)
	}
	logs := r.logs.String()
	if !strings.Contains(logs, string(procMsgInterruptTerm)) {
		t.Errorf("期限的 2/5 处应记录向进程组发送 SIGTERM：\n%s", logs)
	}
	if strings.Contains(logs, string(supMsgForceKill)) {
		t.Errorf("SIGTERM 已经结束进程，不应再强制结束：\n%s", logs)
	}
}
