//go:build windows

package main

import "syscall"

// shortPath 返回 Windows 的 8.3 短路径（例如 C:\PROGRA~1）；没有短路径或查询失败时返回空串。
// 系统临时目录（%TEMP%）常以短路径形式出现，显示路径时需要一并识别。
func shortPath(p string) string {
	long, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		return ""
	}
	buf := make([]uint16, 512)
	n, err := syscall.GetShortPathName(long, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) > len(buf) {
		return ""
	}
	return syscall.UTF16ToString(buf[:n])
}
