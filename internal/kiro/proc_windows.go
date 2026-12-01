package kiro

// 本文件是 Windows 上的孤儿防护（任务 14.2；需求 4.12、4.13；设计 ACP Process Lifecycle 的“关闭与孤儿防护”），
// 在 init 中替换 proc_hook.go 的 procConfigure 与 procAdopt：
//
//   - stdin：插件独占 kiro-cli 的 stdin。Supervisor.spawn 用 cmd.StdinPipe 建立管道，写端只在插件进程中，也不会被
//     插件启动的其他进程继承（os/exec 只让子进程继承显式交给它的句柄）。插件进程结束（包括被强制结束）时系统关闭
//     写端，kiro-cli 读到 EOF 后自行退出（实测 31–48 毫秒），这是正常的退出路径。
//   - Job Object：硬保证。每个 kiro-cli 进程加入一个只属于它的 Job，Job 设置了 JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
//     且不允许脱离，kiro-cli 启动的子孙进程（chat-cli 与 Agent 引擎 node.exe）自动属于同一个 Job。Job 句柄不可继承，
//     只在插件进程中：插件进程结束时系统关闭这最后一个句柄，Job 中的全部进程随之结束，即使 kiro-cli 不理会 stdin
//     关闭。
//   - 创建标志：CREATE_NO_WINDOW 让 kiro-cli 不带控制台窗口运行（它的 stdio 都是管道），Hub 以无控制台方式启动插件
//     时不会弹出窗口。CREATE_SUSPENDED 让进程以挂起方式创建：procAdopt 先把它加入 Job，再恢复主线程，kiro-cli 在
//     加入 Job 之前不执行任何代码，子孙进程也就不会在加入之前逃出 Job。os/exec 不提供 CreateProcess 返回的主线程
//     句柄，恢复时用 Toolhelp 线程快照找到属于该进程的线程。剩下的窗口只有 cmd.Start 中 CreateProcess 返回之后、
//     AssignProcessToJobObject 完成之前的一小段（Start 返回后立即加入 Job）：插件恰好在这期间被强制结束时，挂起的
//     kiro-cli 不在 Job 中，也不会运行到读取 stdin。
//
// 句柄的方法（Supervisor 的调用时机见 proc_hook.go）：
//
//   - Interrupt 不做任何事。Windows 上没有可以发给 kiro-cli 的优雅退出信号：它以 CREATE_NO_WINDOW 创建，不与插件
//     共用控制台，收不到插件发出的 CTRL_BREAK_EVENT；os.Process.Signal(os.Interrupt) 在 Windows 上也没有实现。
//     优雅退出的请求就是 Supervisor 已经关闭的 stdin，之后由 Kill 在关闭期限的 4/5 处结束。
//   - Kill 用 TerminateJobObject 结束 Job 中的全部进程（kiro-cli 及其子孙进程），退出码为 1，与 os.Process.Kill
//     相同；失败时退回只结束 kiro-cli 本身，并返回错误。
//   - Release 关闭 Job 句柄：kiro-cli 已经退出，kill-on-close 让 Job 中残留的子孙进程随之结束。之后 Interrupt 与
//     Kill 不做任何事，不会用到已关闭、可能已被系统复用的句柄值。

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// procJobKillExitCode 是 Kill 结束 Job 中的进程时设置的退出码，与 os.Process.Kill 在 Windows 上使用的相同。
const procJobKillExitCode = 1

// procJobLimits 是 kiro-cli 所在 Job 的限制：只设置 JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE，不设置 BREAKAWAY_OK 与
// SILENT_BREAKAWAY_OK，子孙进程不能脱离 Job。只读。它的地址以 uintptr 传给 SetInformationJobObject，因此放在包级
// 变量中：包级变量不会像 goroutine 栈上的局部变量那样在栈增长时被移动。
var procJobLimits = windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
	BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
		LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
	},
}

func init() {
	procConfigure = procWindowsConfigure
	procAdopt = procWindowsAdopt
}

// procWindowsConfigure 在 cmd.Start 之前加上创建标志 CREATE_NO_WINDOW 与 CREATE_SUSPENDED，保留已有的其他标志。
// 以挂起方式创建的进程由 procWindowsAdopt 恢复。
func procWindowsConfigure(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW | windows.CREATE_SUSPENDED
}

// procWindowsAdopt 在 cmd.Start 之后把 kiro-cli 加入新建的 kill-on-close Job，再恢复以挂起方式创建的进程。
// 无法建立 Job 时照常恢复进程并返回错误：Supervisor 记录警告后改用只结束 kiro-cli 本身的兜底句柄，插件结束后
// kiro-cli 仍会读到 stdin 的 EOF 退出。无法恢复时结束该进程并返回错误，启动随即失败，不必等到初始化超时。
func procWindowsAdopt(cmd *exec.Cmd) (procHandle, error) {
	if cmd.Process == nil {
		return nil, errors.New("kiro-cli 进程尚未启动")
	}
	pid := uint32(cmd.Process.Pid)
	job, jobErr := procNewJob(pid)
	if a := cmd.SysProcAttr; a != nil && a.CreationFlags&windows.CREATE_SUSPENDED != 0 {
		if err := procResumeThreads(pid); err != nil {
			if job != 0 {
				_ = windows.TerminateJobObject(job, procJobKillExitCode)
				_ = windows.CloseHandle(job)
			} else {
				_ = newProcBasicHandle(cmd).Kill()
			}
			return nil, fmt.Errorf("无法恢复以挂起方式创建的 kiro-cli 进程，已结束它：%w", err)
		}
	}
	if jobErr != nil {
		return nil, jobErr
	}
	return &procJobHandle{cmd: cmd, job: job}, nil
}

// procNewJob 新建 kill-on-close 的 Job 并把进程 pid 加入其中，返回 Job 句柄。
func procNewJob(pid uint32) (windows.Handle, error) {
	// 安全属性为 nil：句柄不可继承，只有插件进程持有。
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("创建 Job Object 失败：%w", err)
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&procJobLimits)), uint32(unsafe.Sizeof(procJobLimits))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("设置 Job Object 的 kill-on-close 失败：%w", err)
	}
	// os/exec 不公开进程句柄，按 pid 另开一个。cmd.Process 持有原句柄，Wait 之前 pid 不会被复用。
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("打开 kiro-cli 进程失败：%w", err)
	}
	defer windows.CloseHandle(proc)
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("把 kiro-cli 加入 Job Object 失败：%w", err)
	}
	return job, nil
}

// procResumeThreads 恢复进程 pid 中被挂起的线程。os/exec 不提供 CreateProcess 返回的主线程句柄，这里从 Toolhelp
// 线程快照中找出属于该进程的线程逐个恢复：以挂起方式新建的进程只有主线程，挂起计数为 1，恢复一次即开始运行。
func procResumeThreads(pid uint32) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("创建线程快照失败：%w", err)
	}
	defer windows.CloseHandle(snap)
	var entry windows.ThreadEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	resumed := 0
	for err = windows.Thread32First(snap, &entry); err == nil; err = windows.Thread32Next(snap, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		if rerr := procResumeThread(entry.ThreadID); rerr != nil {
			return rerr
		}
		resumed++
	}
	switch {
	case !errors.Is(err, windows.ERROR_NO_MORE_FILES):
		return fmt.Errorf("枚举线程失败：%w", err)
	case resumed == 0:
		return errors.New("线程快照中没有该进程的线程")
	}
	return nil
}

// procResumeThread 把线程 tid 的挂起计数减一。
func procResumeThread(tid uint32) error {
	th, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, tid)
	if err != nil {
		return fmt.Errorf("打开线程 %d 失败：%w", tid, err)
	}
	defer windows.CloseHandle(th)
	if _, err := windows.ResumeThread(th); err != nil {
		return fmt.Errorf("恢复线程 %d 失败：%w", tid, err)
	}
	return nil
}

// procJobHandle 是加入了 Job 的 kiro-cli 进程（实现 procHandle）。mu 保护 job：Release 关闭句柄之后 Kill 不再使用它。
type procJobHandle struct {
	cmd *exec.Cmd
	mu  sync.Mutex
	job windows.Handle // Release 之后为 0
}

// procMsgInterruptWindows 是 Job 句柄在关闭期限的 2/5 处记录的日志：Windows 上没有可以发给 kiro-cli 的退出信号，
// Interrupt 不做任何事，继续等待它读到 stdin 的 EOF 后退出，到期限的 4/5 仍未退出时由 Kill 结束整个 Job。
const procMsgInterruptWindows redact.Message = "关闭 stdin 后 Kiro CLI 仍未退出；Windows 上没有可以发给它的退出信号，继续等待，超时后强制结束"

// Interrupt 不做任何事：Windows 上优雅退出的请求就是 Supervisor 已经关闭的 stdin（见文件开头的说明）。
func (*procJobHandle) Interrupt() error { return nil }

// InterruptMessage 说明 Windows 上 Interrupt 不发送任何信号。
func (*procJobHandle) InterruptMessage() redact.Message { return procMsgInterruptWindows }

// Kill 结束 Job 中的全部进程；失败时退回只结束 kiro-cli 本身。Release 之后不做任何事。
func (h *procJobHandle) Kill() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.job == 0 {
		return nil
	}
	err := windows.TerminateJobObject(h.job, procJobKillExitCode)
	if err == nil {
		return nil
	}
	if kerr := newProcBasicHandle(h.cmd).Kill(); kerr != nil {
		return fmt.Errorf("结束 kiro-cli 的 Job 失败：%v；结束 kiro-cli 本身也失败：%w", err, kerr)
	}
	return fmt.Errorf("结束 kiro-cli 的 Job 失败，只结束了 kiro-cli 本身：%w", err)
}

// Release 关闭 Job 句柄，Job 中残留的子孙进程随之结束（kill-on-close）。
func (h *procJobHandle) Release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.job != 0 {
		_ = windows.CloseHandle(h.job)
		h.job = 0
	}
}
