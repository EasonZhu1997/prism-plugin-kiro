//go:build !windows

package kiro

import "os/exec"

// versionConfigure 在 Windows 以外的平台上不修改命令：没有控制台窗口的问题。
func versionConfigure(*exec.Cmd) {}
