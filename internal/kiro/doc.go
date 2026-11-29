// Package kiro 封装插件与 Kiro CLI 之间的 ACP 通信。
//
// 插件以固定参数 acp --agent-engine=v3 启动并独占一个后台 kiro-cli 进程，所有会话
// 共用该进程，经 stdio 上换行分隔的 JSON-RPC 2.0 通信。本包包含：定位 kiro-cli 的
// Locator（PRISM_KIRO_CLI、PATH 与平台默认位置）；负责启动、退避重启与孤儿防护的
// Supervisor；JSON-RPC 连接与 ACP 客户端；把运行状态映射为 SDK Diagnostic 的诊断
// 逻辑；以及维护已加载会话、进行中的 Turn、工具审批与选项目录的 SessionManager。
//
// Kiro 的会话数据与 session-leases 只由 kiro-cli 读写，本包不直接访问 ~/.kiro。
package kiro
