//go:build !windows

package main

// shortPath 只在 Windows 上有意义（8.3 短路径），其他平台返回空串。
func shortPath(string) string { return "" }
