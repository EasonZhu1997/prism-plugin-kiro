//go:build !unix && !windows

package main

import "os/exec"

// prepareCommand 在其他平台上不做额外设置。
func prepareCommand(cmd *exec.Cmd) {}

// killTree 在其他平台上只结束 kiro-cli 本身。
func killTree(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// longPath 在其他平台上原样返回。
func longPath(p string) string { return p }

// descendants 在其他平台上不支持枚举进程，返回空。
func descendants(root uint32) []procEntry { return nil }

// aliveOf 在其他平台上不支持检查，返回空。
func aliveOf(entries []procEntry) []procEntry { return nil }

// killPID 在其他平台上不做任何事。
func killPID(pid uint32) {}
