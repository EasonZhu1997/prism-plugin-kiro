//go:build unix

package main

import (
	"os/exec"
	"syscall"
)

// prepareCommand 让 kiro-cli 使用独立进程组，强制结束时连同子孙进程一起结束。
func prepareCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killTree 向 kiro-cli 所在的进程组发送 SIGKILL。
func killTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}

// longPath 在 Unix 上不需要展开短路径。
func longPath(p string) string { return p }

// descendants 在 Unix 上只记录进程组：kiro-cli 使用独立进程组，子孙进程默认留在同一组中。
func descendants(root uint32) []procEntry {
	return []procEntry{{PID: root, Exe: "<进程组>"}}
}

// aliveOf 检查记录的进程组是否还有存活的进程。
func aliveOf(entries []procEntry) []procEntry {
	var out []procEntry
	for _, e := range entries {
		if syscall.Kill(-int(e.PID), 0) == nil {
			out = append(out, e)
		}
	}
	return out
}

// killPID 向记录的进程组发送 SIGKILL（只用于确认属于探针的残留进程）。
func killPID(pid uint32) { _ = syscall.Kill(-int(pid), syscall.SIGKILL) }
