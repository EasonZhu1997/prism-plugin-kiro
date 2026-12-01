// Package adapter 把 PluginBridge v4 方法映射为对 Kiro CLI 的 ACP 调用。
//
// Adapter 实现 SDK 的 RemoteConversationAdapter，以及草稿、历史流、会话详情、会话控制与工具审批等可选接口：probe 与
// discover 上报 Kiro CLI 的统一诊断；listSessions、conversation.select 与 attachSession 只经 session/list 完成，不加载
// 会话；send 与新建会话发出 session/prompt；ACP 的 session/update 与 session/request_permission 经 SessionManager 的
// 钩子转换为 plugin.event 与 history.stream 事件。
//
// 适配器只依赖注入的 kiro.Client、kiro.SessionManager 与 Prober，不直接读写 kiro-cli 的管道，测试中以进程内的 Fake ACP
// 代理替代真实的 Kiro CLI（harness_test.go）。
//
// # 文件归属
//
// 任务 17.1 建立骨架之后，每个文件只由下列任务修改，各任务只改自己的文件（测试文件同样各用各的前缀）：
//
//	adapter.go     17.1  Adapter、Config、New（钩子接线）、编译期断言与共用辅助；结构不再改动
//	errors.go      17.1  统一的错误构造与 Kiro 错误到 Hub 错误的映射（已完成，各组直接使用）
//	doc.go         17.1  本说明
//	harness_test.go 17.1 测试装置（原属 17.2），辅助函数以 harness 开头
//	adapter_test.go 17.1 骨架与装置的测试
//	probe.go       17.2  Probe、Discover、Close
//	sessions.go    18.1  ListSessions、AttachSession、conversation.select、会话记录缓存
//	events.go      19.1  LiveUpdate 与 TurnRecord 到 Plugin_Event 的映射、事件构造
//	subscribe.go   19.2  Subscribe、按会话推送、session/list 轮询
//	attachments.go 20.1  图片附件的校验、编码与元数据（纯函数，标识符以 attachment 开头）
//	send.go        20.2  Send、VerifyVisibility、promptAndAwaitAck
//	body.go        20.2  会话正文读取 readSessionBody（tasks.md 写在 history.go，为并行开发单独成文件）
//	wait.go        21.1  WaitForRun
//	approval.go    22.1  ResolveApproval、审批事件
//	interrupt.go   22.2  Interrupt
//	draft.go       24.1  OpenDraft、controlDraft 的处理函数、StartDraftWithMessage、StartSessionWithMessage
//	history.go     25.1  ReadHistoryStream、实时历史流
//	detail.go      26.1  ReadDetail、detailSnapshot，以及详情与草稿共用的控件构造（含 Vibe/Spec 映射，tasks.md 写在
//	                     draft.go，为了让详情等先于草稿完成而放在这里）
//	control.go     26.2  controlSession 与 controlDraft 的动作分发（17.1 已写好）、切换、重命名与删除
//
// 各组的状态类型（probeState、sessionsState……）定义在本组文件中，由本组的 newXxxState 初始化，Adapter 只持有指针。
//
// # 钩子接线（New）
//
//	SessionHooks.Update            → handleLiveUpdate（events.go），再 historyLiveUpdate（history.go）
//	SessionHooks.TurnEnded         → handleTurnEnded（events.go），再 historyTurnEnded（history.go）
//	SessionHooks.ApprovalRequested → handleApprovalRequested（approval.go）
//	SessionHooks.ApprovalSettled   → handleApprovalSettled（approval.go）
//	SessionHooks.CatalogChanged    → handleCatalogChanged（events.go）
//
// 钩子在每个会话自己的分发 goroutine 中按顺序调用：处理函数必须很快返回，不发 ACP 请求，不等待同一会话的 Turn.Done。
// Turn 结束时 SessionManager 依次调用 TurnEnded、以 cancelled 收敛该 Turn 仍待处理的审批（ApprovalSettled），再释放计数
// （计数归零即 session/close），因此 waitForRun 等 Turn.Done 之后返回时会话已经关闭。
//
// # 跨组函数
//
// 一个方法组用到另一个方法组的功能时，调用定义方文件中的下列函数（骨架阶段是返回零值或“尚未实现”的桩）。格式为
// “函数（定义文件，实现任务）：调用方”。
//
//	refreshSessionList(ctx) ([]kiro.SessionSummary, error)             （sessions.go，18.1）：sessions.go、subscribe.go 轮询（19.2）
//	cachedSession(id) (kiro.SessionSummary, bool)                       （sessions.go，18.1）：events.go（19.1）、detail.go（26.1）、draft.go（24.1）
//	sessionRecord(ctx, id) (kiro.SessionSummary, bool, error)          （sessions.go，18.1）：send.go、body.go（20.2）、draft.go（24.1）、control.go（26.2）
//	rememberSession(rec)                                                （sessions.go，18.1）：draft.go（24.1）、control.go rename（26.2）、events.go 的 Turn 期间标题（D14）
//	forgetSession(id)                                                   （sessions.go，18.1）：control.go delete（26.2）
//	nativeSessionOf(rec) pluginbridge.NativeSession                     （sessions.go，18.1）：sessions.go、draft.go（24.1）
//	selectConversation(ctx, req)                                        （sessions.go，18.1）：control.go 的分发
//	sessionEvent(id, type, status, summary, extra) PluginEvent          （events.go，19.1）：events.go、approval.go（22.1）、control.go（26.2）、subscribe.go（19.2）、send.go（20.2）
//	nativeSessionPayload(id) map[string]any                             （events.go，19.1）：sessionEvent、subscribe.go 轮询的 session.deleted（19.2）、control.go delete（26.2）
//	sessionHint(rec, change) map[string]any                             （events.go，19.1）：events.go、subscribe.go（19.2）
//	sessionHintNow(rec, change) map[string]any                          （events.go，D13）：subscribe.go（19.2）、control.go（26.2）
//	sessionsHintMetadata(rec, pluginTurn, pluginApproval) map[string]string （sessions.go，D13）：sessions.go、events.go（19.1）
//	hintMetadata(rec, endedRunID) map[string]string                     （sessions.go，D13）：events.go（19.1）
//	terminalEvent(rec kiro.TurnRecord) PluginEvent                      （events.go，19.1）：events.go、wait.go（21.1）
//	publishSessionEvent(id, ev)                                         （subscribe.go，19.2）：events.go（19.1）、approval.go（22.1）、control.go（26.2）、send.go（20.2）
//	publishReplyProgress(id, runID, ev)                                 （subscribe.go，D15）：events.go（19.1）
//	closeSubscriptions()                                                （subscribe.go，19.2）：probe.go Close（17.2）
//	promptAndAwaitAck(ctx, id, cwd, prompt) (SendReceipt, *kiro.Turn, error) （send.go，20.2）：send.go、draft.go（24.1）
//	readSessionBody(ctx, id, enough) (sessionBody, error)               （body.go，20.2）：send.go VerifyVisibility、history.go（25.1）
//	closeHistoryStreams()                                               （history.go，25.1）：probe.go Close（17.2）
//	detailSnapshot(id) map[string]any                                   （detail.go，26.1）：detail.go、events.go（19.1）、approval.go（22.1）、control.go（26.2）、send.go（20.2）、subscribe.go 轮询（D14）
//	detailSnapshotAfterTurn(rec, liveTitle) map[string]any              （detail.go，D14）：events.go 的终态事件（19.1）
//	approvalView(ap kiro.Approval) map[string]any                       （detail.go，26.1）：detail.go、approval.go（22.1）
//	catalogControls(cat, sel controlSelection) (fields, actions)        （detail.go，26.1）：detail.go、draft.go（24.1）
//	planModeControl(cat, currentMode) (map[string]any, bool)            （detail.go，26.1）：detail.go
//	planModeTarget(cat, enabled) (string, bool)                         （detail.go，26.1）：control.go（26.2）、draft.go（24.1）
//	controlDraftAction(ctx, req, action)                                （draft.go，24.1）：control.go 的分发
//	attachmentPrompt、attachmentMetadata、attachmentBlockMetadata 等    （attachments.go，20.1）：send.go、draft.go、events.go、history.go
//
// 已实现、各组直接使用的辅助：adapter.go 的 now、sleep、withTimeout、deadlineExceeded、advertises、sessionIDOf、
// truncateText、errField；errors.go 的 newHubError、notImplemented、invalidParams、staleTarget、draftStale、sessionBusy、
// sessionInUse、errSessionNotFound、unsupportedAction、isStaleTarget、isDraftStale 与 mapError；control.go 的
// normalizeAction、switchConfigID、targetOptionID、targetEnabled；events.go 的事件类型、状态与 payload 键常量；detail.go 的
// permissionLabelOn、permissionLabelOff。
//
// # 约定
//
//   - 并发：每组只读写自己的状态、只用自己的锁；持有本组的锁时不调用其他组的函数，也不调用会发出 ACP 请求的方法。
//     interrupt、resolveApproval、waitForRun、readDetail 与 probe 从不等待会话的发送锁或 ACP 响应（设计 Concurrency Model）。
//   - 期限：在 a.clock 上计时（withTimeout、sleep），长期工作派生自 a.life（adapter.close 时取消），不绑定请求 context。
//   - 日志：中文常量消息加结构化字段，不写正文；带 session_id 的日志不得同时含 session/new、session/load、session/close，
//     记录错误用 errField。
//   - 错误：经 errors.go 构造或映射；control_target_stale: 的错误外面不要再包文字。
package adapter
