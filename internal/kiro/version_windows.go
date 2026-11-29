package kiro

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// versionConfigure 让 `kiro-cli --version` 以创建标志 CREATE_NO_WINDOW 运行，保留已有的其他标志。Hub 以无控制台
// 方式启动插件，插件再启动控制台程序时，系统默认为它新建一个控制台窗口，读取版本时就会闪出一个窗口；这条命令的
// stdout 是管道，stdin 与 stderr 接空设备，不需要控制台。不复用 procConfigure：它另加的 CREATE_SUSPENDED 要由
// procAdopt 恢复进程，这里没有这一步。
func versionConfigure(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
}
