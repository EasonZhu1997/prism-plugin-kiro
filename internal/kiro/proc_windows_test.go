package kiro

// 本文件是 Windows 上孤儿防护的测试（任务 14.2），以及 proc_orphan_test.go 用到的平台相关部分：按进程句柄等待
// 进程退出，不受 pid 复用的影响。

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// 覆盖：需求 4.13（插件进程被强制结束后 10 秒内 kiro-cli 结束。Windows 上由 kill-on-close 的 Job Object 保证：
// 场景中的 fake-kiro-cli 不理会 stdin 关闭、60 秒内不会自行退出，插件结束后只有 Job 能结束它，记录中也没有它
// 自行退出）
func TestProcWindowsJobEndsOrphanedCLI(t *testing.T) {
	records := filepath.Join(t.TempDir(), "records")
	plugin := procTestStartPlugin(t, procTestStubbornScenario(), records)
	cli := procTestWatch(t, plugin.cliPID)
	if cli.waitExit(procTestStillRunning) {
		t.Fatal("插件结束之前 kiro-cli 不应退出")
	}
	killed := time.Now()
	plugin.kill()
	if !cli.waitExit(procTestOrphanDeadline - time.Since(killed)) {
		t.Fatalf("插件被强制结束后 %v 内 kiro-cli（pid %d）没有退出", procTestOrphanDeadline, plugin.cliPID)
	}
	t.Logf("插件被强制结束 %v 之后 kiro-cli 退出，退出码 %d", time.Since(killed).Round(time.Millisecond), cli.exitCode(t))
	if exits := procTestRecords(t, records).Exits(); len(exits) != 0 {
		t.Errorf("kiro-cli 不理会 stdin 关闭，不应自行退出，应由 Job Object 结束：%+v", exits)
	}
}

// procTestProcess 是测试观察的进程，持有它的进程句柄。
type procTestProcess struct {
	pid int
	h   windows.Handle
}

// procTestWatch 打开进程 pid 的句柄，之后按句柄等待，不受 pid 复用的影响；须在进程仍被父进程持有时调用。测试结束时
// 进程仍在运行就结束它。
func procTestWatch(t *testing.T, pid int) *procTestProcess {
	t.Helper()
	access := uint32(windows.SYNCHRONIZE | windows.PROCESS_QUERY_LIMITED_INFORMATION | windows.PROCESS_TERMINATE)
	h, err := windows.OpenProcess(access, false, uint32(pid))
	if err != nil {
		t.Fatalf("打开进程 %d 失败：%v", pid, err)
	}
	p := &procTestProcess{pid: pid, h: h}
	t.Cleanup(func() {
		if !p.waitExit(0) {
			_ = windows.TerminateProcess(h, 1)
		}
		_ = windows.CloseHandle(h)
	})
	return p
}

// waitExit 在 d 内等待进程退出，返回它是否已经退出。
func (p *procTestProcess) waitExit(d time.Duration) bool {
	ev, err := windows.WaitForSingleObject(p.h, uint32(max(d, 0).Milliseconds()))
	return err == nil && ev == windows.WAIT_OBJECT_0
}

// exitCode 返回已退出进程的退出码。
func (p *procTestProcess) exitCode(t *testing.T) uint32 {
	t.Helper()
	var code uint32
	if err := windows.GetExitCodeProcess(p.h, &code); err != nil {
		t.Fatalf("读取进程 %d 的退出码失败：%v", p.pid, err)
	}
	return code
}

// procTestWantPlatformHandle 断言 kiro-cli 由 Job Object 句柄接管，而不是只结束进程本身的兜底句柄。
func procTestWantPlatformHandle(t *testing.T, h procHandle) {
	t.Helper()
	if _, ok := h.(*procJobHandle); !ok {
		t.Fatalf("kiro-cli 应由 Job Object 句柄接管，实际 %T", h)
	}
}

// procTestWantClosedBy 断言 Close 在 Windows 上经 Kill 结束了 kiro-cli：Interrupt 不做任何事，期限的 2/5 处的日志
// 如实说明没有发送信号，4/5 处 TerminateJobObject 以 procJobKillExitCode 结束 Job 中的进程。
func procTestWantClosedBy(t *testing.T, r *supTestRig, p *supProc) {
	t.Helper()
	if p.exitCode != procJobKillExitCode {
		t.Errorf("退出码 = %d，期望 Kill 结束 Job 时的 %d", p.exitCode, procJobKillExitCode)
	}
	logs := r.logs.String()
	if !strings.Contains(logs, string(procMsgInterruptWindows)) {
		t.Errorf("期限的 2/5 处应记录 Windows 上不发送信号、继续等待：\n%s", logs)
	}
	if !strings.Contains(logs, string(supMsgForceKill)) {
		t.Errorf("应在期限的 4/5 处强制结束：\n%s", logs)
	}
}
