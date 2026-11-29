// Package adapter 把 PluginBridge v4 方法映射为对 Kiro CLI 的 ACP 调用。
//
// Adapter 实现 SDK 的 RemoteConversationAdapter，以及草稿、历史流、会话详情、
// 会话控制与工具审批等可选接口：probe 与 discover 上报 Kiro CLI 的统一诊断；
// listSessions、conversation.select 与 attachSession 只经 session/list 完成，不加载会话；
// send 与新建会话发出 session/prompt；ACP 的 session/update 与
// session/request_permission 被转换为 plugin.event 与 history.stream 事件。
//
// 适配器只依赖注入的 kiro.Client 接口，不直接读写 kiro-cli 的管道，测试中以
// Fake ACP 代理替代真实的 Kiro CLI。
package adapter
