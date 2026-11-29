// kiro-adapter 是 prism-plugin-kiro 插件的可执行入口，由 Prism Hub 以子进程方式启动。
//
// 当前是项目骨架阶段的最小入口：在编译期引用 SDK 的 Diagnostic 类型与
// ProtocolVersion 常量，确认 go.mod 锁定的 SDK 版本包含 Hub 0.1.24 统一诊断所需的
// Diagnostic 类型，并让 go mod tidy 保留 SDK 依赖。协议版本校验、构造适配器并在
// stdin/stdout 上运行 PluginBridge 服务端的完整装配由后续任务完成。
package main

import (
	"fmt"
	"os"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

// 编译期确认：SDK v0.1.1 及更早的版本既没有 Diagnostic 类型，也没有
// Capability.Diagnostics 字段，锁定的版本不满足要求时这里无法通过编译。
var _ = pluginbridge.Capability{Diagnostics: &pluginbridge.Diagnostic{}}

func main() {
	// stdout 只允许写 PluginBridge 消息，提示信息一律写 stderr。
	fmt.Fprintf(os.Stderr, "prism-plugin-kiro：入口尚未装配，暂不处理 PluginBridge v%s 请求\n", pluginbridge.ProtocolVersion)
	os.Exit(1)
}
