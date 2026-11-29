package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// sdkModule 是 Prism 插件 SDK 的模块路径，以 SDK go.mod 的声明为准。
const sdkModule = "github.com/Rokid-Prism/prism-plugin-sdk"

// lockedSDKDir 返回 go.mod 锁定版本的 SDK 在 Go 模块缓存中的目录，需在本仓库目录（或其子目录）中调用。
// 模块还没有下载时，先用 go mod download 按锁定版本下载再查询。
func lockedSDKDir() (string, error) {
	dir, err := goListSDKDir()
	if err != nil || dir != "" {
		return dir, err
	}
	if out, err := goCommand("mod", "download", sdkModule).CombinedOutput(); err != nil {
		return "", fmt.Errorf("go mod download %s 失败：%v：%s", sdkModule, err, strings.TrimSpace(string(out)))
	}
	if dir, err = goListSDKDir(); err == nil && dir == "" {
		err = fmt.Errorf("下载后 go list 仍未给出 %s 的目录", sdkModule)
	}
	return dir, err
}

func goListSDKDir() (string, error) {
	cmd := goCommand("list", "-m", "-f", "{{.Dir}}", sdkModule)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go list -m %s 失败：%v：%s", sdkModule, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// goCommand 构造 go 子命令。设置 GOWORK=off，避免外层目录的 go.work 把 SDK 换成本机的其他 checkout。
func goCommand(args ...string) *exec.Cmd {
	cmd := exec.Command("go", args...)
	cmd.Env = append(os.Environ(), "GOWORK=off")
	return cmd
}
