package kiro

import (
	"context"
	"io"
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// 覆盖：需求 7.6（Windows 上读取版本时不弹出控制台窗口：kiro-cli --version 以 CREATE_NO_WINDOW 运行，不带
// procConfigure 另加的 CREATE_SUSPENDED；versionConfigure 保留命令已有的其他设置）
func TestVersionCommandNoWindow(t *testing.T) {
	cmd := versionCommand(context.Background(), `C:\tools\kiro-cli.exe`, io.Discard)
	a := cmd.SysProcAttr
	if a == nil || a.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Fatalf("kiro-cli --version 应带 CREATE_NO_WINDOW：%+v", a)
	}
	if a.CreationFlags&windows.CREATE_SUSPENDED != 0 {
		t.Errorf("kiro-cli --version 不应以挂起方式创建：%#x", a.CreationFlags)
	}
	if len(cmd.Args) != 2 || cmd.Args[1] != "--version" || cmd.Stdin != nil || cmd.Stderr != nil || cmd.WaitDelay != versionWaitDelay {
		t.Errorf("命令 = %v，stdin %v，stderr %v，WaitDelay %v", cmd.Args, cmd.Stdin, cmd.Stderr, cmd.WaitDelay)
	}

	keep := &exec.Cmd{SysProcAttr: &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP, HideWindow: true}}
	versionConfigure(keep)
	if f := keep.SysProcAttr.CreationFlags; f != windows.CREATE_NEW_PROCESS_GROUP|windows.CREATE_NO_WINDOW || !keep.SysProcAttr.HideWindow {
		t.Errorf("应保留已有的设置、只加 CREATE_NO_WINDOW：CreationFlags = %#x，HideWindow = %v", f, keep.SysProcAttr.HideWindow)
	}
}
