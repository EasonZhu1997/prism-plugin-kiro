// Package bridgeserver 实现插件面向 Prism Hub 的 PluginBridge v4 stdio 服务端。
//
// Hub 在插件的 stdin 与 stdout 上以换行分隔的 JSON 发送请求、接收响应与事件，
// 线上字段为 snake_case。SDK 自带的 StdioServer 按顺序处理请求，一个未返回的
// adapter.waitForRun 会挡住随后的 interrupt 与 resolveApproval，因此本包自行实现
// 并发分发：单个 reader goroutine 按行读取请求，每条请求在独立的 goroutine 中处理，
// 由互斥量保护的编码器串行化全部 stdout 写入。
//
// 请求、响应、plugin.event 与 history.stream 的信封以及 snake_case 转换规则与 SDK
// 保持字节级一致，载荷直接复用 SDK 导出的类型。stdout 只写 PluginBridge 消息，
// 日志一律写 stderr。
package bridgeserver
