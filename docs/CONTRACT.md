# Kiro CLI ACP 契约（V3 引擎）

本文记录 prism-plugin-kiro 与 `kiro-cli acp --agent-engine=v3` 之间的 ACP 线上形状，供 internal/kiro 与 Fake_ACP_Agent（conformance/fakeacp）实现时对照。每一项都标注来源：

- **已实测**：conformance/acpprobe 对真实 kiro-cli 的记录。对应的脱敏夹具在 `conformance/fakeacp/testdata/`，文件名见各节末尾。
- **冒烟实测（3.7.1）**：conformance/real_smoke.py 经插件驱动真实 kiro-cli 3.7.1 时观察到的结果。只有插件一侧的记录（PluginBridge 帧与插件日志），没有原始 ACP 帧，也没有对应的夹具。
- **推测**：没有实测到。依据 [Kiro V3 ACP 迁移文档](https://kiro.dev/docs/cli/v3/acp-migration/)、[Kiro ACP 文档](https://kiro.dev/docs/cli/acp/)、ACP v1 规范，或 kiro-cli 3.7.0 安装目录中的代码（自带客户端 tui.js，以及 `kas/` 下内置引擎 @kiro/agent 的 acp-server.js）。依据引擎代码的写作“推测（源码）”。夹具在 `inferred.json`。

运行时以 Initialize_Result 的公布为准：标准方法看 agentCapabilities，Kiro 扩展看 `agentCapabilities._meta.kiro.extensionMethods`（下称 Extension_Method_List）。

## 实测环境

| 项 | 值 |
| --- | --- |
| Kiro CLI | 3.7.0（`kiro-cli --version` 输出 `kiro-cli 3.7.0`），Windows x64，以管理员身份运行，已登录 |
| 启动命令 | `kiro-cli acp --agent-engine=v3`，进程工作目录为探针新建的一次性项目目录 |
| 客户端声明 | initialize 的 protocolVersion 为 1，clientCapabilities 为 `{}`，clientInfo 名称为 prism-plugin-kiro |
| 日期 | 2026-11-29 |
| 运行 | 第一轮：唯一的 prompt 因账户月度额度用尽被拒。补测：一次 `-no-prompt` 演练；正式探测 1 发送 3 个 prompt（approval、cancel、image）；正式探测 2 发送 2 个 prompt（reply、conflict，用户另行授权）。每轮都启动多个 kiro-cli 进程，结论互相一致 |
| 3.7.1 的观察 | 2026-11-30，本机 kiro-cli 自动更新到 3.7.1（`kiro-cli --version` 输出 `kiro-cli 3.7.1`）。没有重新运行探针，夹具仍是 3.7.0 的记录。冒烟测试覆盖的场景都通过（图片场景的判定方法改过一次，见“session/cancel”），另观察到：推理强度按模型出现（见“session/new”与“session/set_config_option”），模型目录从 8 个增加到 22 个，被中断的请求留在会话上下文中 |
| Hub 安装验证 | Prism Hub 0.1.24 桌面端，Windows x64：以本地路径安装插件并开启远程访问，结论见“后续决定”的 D12；开启远程访问后观察 Hub 日志得到的结论见 D13 |
| Panel 端到端检查 | 2026-11-30，Prism Hub 0.1.24 桌面端与浏览器中的 Prism Panel，Kiro CLI 3.7.1：结论见“后续决定”的 D14、D15，以及“session/list”中 Kiro IDE 会话的观察 |
| 3.8.0 的复核 | 2026-12-01，本机 kiro-cli 自动升级到 3.8.0 后重新运行探针，见“Kiro CLI 3.8.0 复核”一节 |

重新运行（需要额度）：

```
go run ./conformance/acpprobe                              # 默认发送 approval、cancel、image
go run ./conformance/acpprobe -prompts reply,conflict      # 带游标的历史、replayLimit 与会话占用冲突
go run ./conformance/acpprobe -no-prompt                   # 不消耗额度的演练
go run ./conformance/acpprobe sanitize -in <探针输出目录> -fixtures conformance/fakeacp/testdata -check docs/CONTRACT.md
```

探针只操作自己创建的会话（A 用于 prompt；B、C、D 用于新建参数与删除），结束时删除这些会话与一次性项目目录，并确认它启动的 kiro-cli 进程及其子孙进程都已退出；session/list 只读。整个探针至多发送 3 个 prompt。额度用尽或需要登录时立即停止，只做清理。原始协议帧与日志写在仓库之外，默认目录为系统临时目录下的 `prism-kiro-delivery/acpprobe-<时间戳>/`。

## 传输与进程（已实测）

- stdout 每行一个 JSON-RPC 2.0 对象，没有出现无法解析的行。
- 以管理员身份运行时 stderr 固定输出两行提权警告，没有其他内容：
  - `Warning: Kiro CLI is running as Administrator. Tools and commands have elevated access to files and system settings. Restart in a terminal without administrator privileges unless elevated access is intentional.`
  - `Hide this warning: kiro-cli settings app.warnOnElevatedPrivileges false`
- initialize 约 0.9 秒返回（升级后第一次启动约 2.6 秒）。
- 每个 kiro-cli 进程有一个 node.exe 子进程（内置引擎）。关闭 stdin 后，kiro-cli 在 31 到 48 毫秒内退出（第一轮为 283 到 327 毫秒），stdout 几乎同时关闭，子进程随之退出；补测的三次运行共启动 11 个 kiro-cli 进程，都不需要强制结束，探针结束时没有残留进程。
- kiro-cli 自己把日志写到 `~\.kiro\logs\<时间戳>-<pid>\` 下的 kiro.log、mcp.log 与 powers.log，路径在 Initialize_Result 的 `_meta.kiro.logging` 中公布。插件不读写这些文件。
- 入站请求只出现过 session/request_permission。

夹具：`process_lifecycle.json`。

## initialize（已实测）

请求：

```json
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{},"clientInfo":{"name":"prism-plugin-kiro","version":"<插件版本>"}}}
```

响应的 result 只有 `protocolVersion`（1）、`agentCapabilities` 与 `authMethods` 三个键，**没有 agentInfo**。

| 字段 | 实测值 |
| --- | --- |
| agentCapabilities.loadSession | true |
| agentCapabilities.promptCapabilities | `{"image": true, "embeddedContext": true}` |
| agentCapabilities.mcpCapabilities | `{"http": true, "sse": true}` |
| agentCapabilities.sessionCapabilities | `{"list": {}, "delete": {}, "close": {}, "fork": {"_meta": {"kiro": {"messageId": true}}}}`，没有 resume |
| `_meta.kiro.replayMarking` | true |
| `_meta.kiro.strictSessionLoad` | true |
| `_meta.kiro.sessionSources` | local、remote |
| `_meta.kiro.sessionListScopes` | workspace、user |
| `_meta.kiro.executionTargets` | local、cloud-sandbox |
| `_meta.kiro` 的其他键 | autoCompactionThreshold（default、min、max）、autoMoveToBackground、checkpoints、codeReview、logging（logDir、channels[{name, filePath}]）、modelFallbackReporting、policyNotifications、sessionList、sharedModelPicker、sourceProviders |
| authMethods | `[{"id":"aws-builder-id","name":"AWS Builder ID"},{"id":"aws-iam-identity-center","name":"AWS IAM Identity Center"}]`，已登录时也返回 |

Extension_Method_List 共 55 个字符串。与插件相关的有 `_kiro/session/history`、`_kiro/session/rename`、`_kiro/session/delete` 与 `_kiro/configuration/getState`。**不含 `_session/steer`**，也没有名称含 close、release、lease、unload、detach 的扩展方法；释放会话靠标准的 session/close。其余公布的方法：`_kiro/knowledge`、`_kiro/memory/*`、`_kiro/codeIntelligence`、`_kiro/environment/*`、`_kiro/session/context|compact|recap|export|recordRelationship`、`_kiro/job/*`、`_kiro/config/template`、`_kiro/permissions/presets/*`、`_kiro/configuration/set`、`_kiro/gateway/setKey|removeKey`、`_kiro/workflow/*`、`_kiro/sourceProviders/*`。

initialize 返回后 3 秒内会收到 `_kiro/memory/syncStatus` 通知。

夹具：`initialize.json`。

## -32000 错误的区分

kiro-cli 把多种错误都报成 -32000，必须按 `data.errorType`（没有 data 时按 message）区分，不能只看错误码：

| data.errorType | 来源 | message | 插件处理 |
| --- | --- | --- | --- |
| UsageLimitReachedError | 已实测（第一轮） | `You've reached your monthly usage limit. Please return next month to continue building. (Request ID: <uuid>)`；data 另有 retryErrorType（CLIENT_ERROR）、actions（upgradePlan）、requestId | run.failed，中文说明本月用量已达上限 |
| SessionHeldElsewhereError | 已实测（补测） | `This session is loaded in another program, <持有方 clientInfo 名称> (pid <pid>), which owns its execution. Close the session there to drive it from here.`；data 另有 retryErrorType（CLIENT_ERROR） | session_in_use，见“会话占用” |
| SignInRequiredError | 推测（源码） | `Sign in to Kiro to send a prompt.`；data 另有 retryErrorType（CLIENT_ERROR） | 需要认证，诊断提示在终端运行 `kiro-cli login` |
| （无 data） | 推测（源码） | `Authentication token is invalid: <原因>`、`Auth refresh callback failed: <原因>` | 需要认证 |

按 Kiro ACP 文档，未登录时 initialize 照常返回，其余请求返回认证错误；本次处于已登录状态，没有触发。已登录时 authMethods 也有两项，不能据此判断是否需要登录。

夹具：`session_prompt_usage_limit.json`、`session_prompt_held_elsewhere.json`；`inferred.json` 的 authRequired。

## session/list（已实测）

请求的 params 为 `{}`，不带 cwd。翻页时传 `{"cursor": "<上一页的 nextCursor>"}`（ACP 规范；实测结果只有一页，没有出现 nextCursor）。kiro-cli 自带客户端还会在 `_meta.kiro` 中传 sessionSource（local、remote、all）与 listScope（workspace、user、both），插件只要本机会话，不需要传（推测）。

响应示例（占位值）：

```json
{"sessions":[{"sessionId":"sess_<uuid>","cwd":"<绝对路径>","title":"<标题>","updatedAt":"2026-11-29T13:17:54.100Z","_meta":{"kiro":{"agentMode":"vibe","createdAt":"2026-11-29T13:17:39.823Z","executionTarget":{"kind":"local"},"source":"local","status":"waiting_on_user","sessionRelationships":{},"workflows":{"enabled":false}}}}]}
```

- 会话 ID 形如 `sess_<uuid>`，不是裸 UUID。不带 cwd 时返回所有工作目录的本机会话。
- `_meta.kiro` 的常见键：agentMode、createdAt、executionTarget.kind、source、status、sessionRelationships、workflows.enabled。部分会话另有 description、policyPreset[]、shellType、settings.goal.enabled 与 settings.workflows.enabled。
- 实测取值：source 只有 local；executionTarget.kind 只有 local；agentMode 有 vibe、spec、quick-spec；status 有 idle、in_progress（Turn 进行中）、waiting_on_user（审批待处理）与 failed（最后一个 Turn 失败）。
- **status 只反映调用方 kiro-cli 进程的状态**：会话 A 的 Turn 在 p1 中进行时，p1 的列表依次显示 in_progress、waiting_on_user、in_progress、idle；同一时刻 p2、p3 的列表一直显示 idle（3.8.0 复核相同）。因此插件看不到另一个 kiro-cli 进程中正在运行的 Turn。
- **Kiro IDE 的会话**（Panel 端到端检查，Kiro CLI 3.7.1，不是探针的记录）：探针没有测试 Kiro IDE。端到端检查中，一个在 Kiro IDE 中使用的会话，插件给 Hub 的目录提示在 133 次刷新中有 85 次为运行中；插件没有在该会话发起 Turn，按插件的映射规则，这些时刻插件读到的 status 是 in_progress 或 waiting_on_user。原因没有查明，也没有逐次核对 Kiro IDE 当时是否在运行任务。所以不能认为其他客户端的 Turn 一律显示为 idle，也不能据此判断其他客户端是否在运行任务（README 的已知限制第 5 条）。
- updatedAt 在标题变化（首条消息生成标题、重命名）与 status 变化时更新。
- 条目中没有任何占用信息（lease、owner、pid、locked 一类字段）。

夹具：`session_list.json`。只保留探针会话的条目；第一个结果末尾附按真实条目结构合成的条目，ID、标题、路径与时间均为占位值。

## _kiro/configuration/getState（已实测）

请求的 params 为 `{"observer":"connection"}` 或 `{"observer":"session","sessionId":"sess_<uuid>"}`。

响应结构：

```json
{"view":{"observer":"session","sessionId":"sess_<uuid>"},"layers":[{"id":"kiro-agent-defaults","name":"<名称>"}],"settings":[{"krn":"krn:::setting/memoryMode","value":"<值>","compose":"<规则>","assertions":[{"layer":"<层>","compose":"<规则>"}],"contributions":[{"layer":"<层>","stated":{"used":true,"value":"<值>"}}]}],"resources":[{"type":"steering","compose":"append","assertions":[],"pureAssertions":[],"items":[{"krn":"krn:kiro-agent-defaults::steering/<名称>","layer":"kiro-agent-defaults","standing":{"kind":"active"},"value":{"name":"<名称>","uri":"<URI>","inclusion":"manual"}}]}]}
```

- layers 有 kiro-agent-defaults、client-defaults 与 kiro-service；settings 中还出现 user-synced 层。
- connection 视图的设置项为 `krn:::setting/cloudMemory` 与 `krn:::setting/modelFallback/<模型>`；session 视图另有 memoryMode、memoryReflection 与 workflows。resources 的 type 有 steering、agent 与 workflow。
- **不含模型、模式或推理强度目录**，不能用来刷新 Option_Catalog。

夹具：`kiro_configuration_getState.json`，只保留结构、内置资源与设置项的 krn，其余取值已脱敏。

## session/new（已实测）

请求：

```json
{"cwd":"<绝对路径>","mcpServers":[],"_meta":{"kiro":{"modeId":"spec","modelId":"claude-sonnet-4.5"}}}
```

`_meta` 可以省略。30 到 100 毫秒返回。响应：

- `sessionId`。
- `modes`：`{"currentModeId":"vibe","availableModes":[{"id","name","description","_meta":{"kiro":{"source","resource":{"resourceType","source":{"origin"}},"welcomeMessage"}}}]}`，welcomeMessage 只有部分模式有。
- `configOptions`：每项为 `{"id","name","description","category","type":"select","currentValue","options":[{"value","name","description","_meta"}]}`，description 与 category 只有部分项有。
- `_meta`：会话清单，键有 agentMode、createdAt、disableAutoCompaction、ftaEnabled、id、lastModifiedAt、memoryConfig（mode、reflection）、modelId、schemaVersion、semanticReviewEnabled、source、specPlanEnabled、specSkipClarificationEnabled、specWorkflow、title、workflowsEnabled、workspacePaths[]、kiro（presetStores[]、sessionRelationships、workflows），以及回显请求 `_meta.kiro` 的 `_meta._meta.kiro`。

configOptions 的实测内容：

| id | category | 默认值 | 取值 |
| --- | --- | --- | --- |
| mode | mode | vibe | vibe（名称为 Default）、spec、quick-spec、bug-fix、plan、autonomous、semantic_reviewer |
| model | model | auto | 3.7.0 为 8 个：auto、claude-sonnet-4.5、claude-haiku-4.5、deepseek-3.2、minimax-m2.5、minimax-m2.1、glm-5、qwen3-coder-next。3.7.1（冒烟实测）为 22 个，另有 claude-opus-5.5、claude-sonnet-5.5、claude-haiku-5.5、gpt-5.6-sol、gpt-5.6-terra、gpt-5.6-luna、grok-4.7、claude-opus-5、claude-sonnet-5、claude-opus-4.8、claude-opus-4.7、claude-opus-4.6、claude-sonnet-4.6 与 claude-opus-4.5 |
| effortLevel | 未记录 | claude-opus-5.5 下为 medium | low、medium、high、xhigh、max。只在当前模型支持推理强度时出现（3.7.1 冒烟实测，见下文）；3.7.0 没有 |
| memoryReflection | — | off | on、off |
| autopilot | — | on | on（Autopilot：工具无需确认即执行）、off（Supervised：修改文件前请求审批） |
| sessionToolsMessaging | — | off | on、off |
| contentCollection | — | enabled | enabled、disabled |

- 模型选项的 `_meta.kiro` 有 hasEffort、thinkingToggleable、rateMultiplier 与 rateUnit（Credit）。3.7.0 实测：本账号所有模型的 hasEffort 都是 false，没有 configId 为 effortLevel 的配置项。
- **推理强度按模型出现（3.7.1 冒烟实测）**：configId 为 effortLevel 的配置项只在会话当前模型支持推理强度时出现在 configOptions 中。会话的 model 为 auto 时没有该项；用 session/set_config_option 把 model 切到 claude-opus-5.5 后出现，取值为 low、medium、high、xhigh、max，当前值为 medium；切回 auto 后消失。插件只看每次收到的完整 configOptions 中有没有 effortLevel，不看 hasEffort（3.7.1 中 hasEffort 的取值没有记录）。
- modes 与 mode 配置项列出同一组模式。模式来自 agent 资源（`resource.resourceType` 为 agent），会随内置与用户的 agent 变化，不能写死。
- `_meta.kiro.modeId` 与 `_meta.kiro.modelId` 被接受：会话 B 的 currentModeId 与 model 的 currentValue 就是请求的值。`_meta.kiro.effortLevel` 没有测试；插件不传它，草稿中选择的推理强度在 session/new 之后用 session/set_config_option 应用（见“后续决定”的 D11）。
- 返回后 3 秒内依次收到 config_option_update、session_info_update（kind 为 context_usage）与 available_commands_update，以及一批 `_kiro/*` 通知（见“其他通知”）。
- 把会话 A 的 autopilot 改为 off 不影响新会话的默认值：随后新建的会话 B 仍为 on。
- 新建会话的进程同时取得该会话的占用（见“会话占用”）。

夹具：`session_new.json`（会话 A、带 `_meta.kiro` 的会话 B，以及会话 C、D）。

## session/set_config_option（已实测）

请求为 `{"sessionId","configId","value"}`，约 6 毫秒返回。响应为 `{"configOptions":[...]}`（完整列表），随后推送一条 config_option_update（同样是完整列表）。实测：会话 A 的 autopilot 从 on 改为 off，之后 agent 执行 shell 命令前发出 session/request_permission；会话 B 的 model 从 claude-sonnet-4.5 改为 auto。

推理强度（3.7.1 冒烟实测）：会话模型为 claude-opus-5.5 时，configId 为 effortLevel 的 set_config_option 依次切到 low 与 medium 都成功，插件刷新后的详情显示新值。切换 model 会改变 configOptions 的组成：切到 claude-opus-5.5 后列表中出现 effortLevel，切回 auto 后消失。因此插件按每次响应与 config_option_update 中的完整列表刷新 Option_Catalog。3.7.0 没有 effortLevel，夹具中没有这些交换。

夹具：`session_set_config_option.json`。

## session/set_mode（已实测）

请求为 `{"sessionId","modeId":"quick-spec"}`，响应为 `{}`。随后收到 available_commands_update、config_option_update（mode 配置项的 currentValue 变为新模式）、session_info_update（context_usage），以及 `_kiro/policy/changed`、`_kiro/tools/didChange` 与 `_kiro/steering/documents_changed`。**没有 current_mode_update**。

模式保存在会话中：进程退出后重新加载，mode 仍为 quick-spec，session/list 的 agentMode 也变为 quick-spec。

夹具：`session_set_mode.json`。

## session/prompt（已实测）

请求：

```json
{"sessionId":"sess_<uuid>","prompt":[{"type":"text","text":"<消息>"},{"type":"image","mimeType":"image/png","data":"<base64>"}]}
```

字段名是 `prompt`（ACP 标准，kiro-cli 自带客户端也这样传）；Kiro ACP 文档示例写的 `content` 与此不符。

成功响应只有一个键：`{"stopReason":"end_turn"}` 或 `{"stopReason":"cancelled"}`，没有 `_meta`。refusal、max_tokens 与 max_turn_requests 没有安全的触发方式，未实测。

实测的 Turn（时间相对写出 prompt）：

| 场景 | 结果 | 耗时 | 第一条 session/update | 关键时间点 |
| --- | --- | --- | --- | --- |
| approval：autopilot 为 off，让 agent 执行 `echo hello > acpprobe.txt` | end_turn | 13.8 秒（其中约 9.2 秒是探针故意推迟回复审批） | config_option_update，6 ms；user_message_id_assigned，20 ms | turn_start 49 ms；tool_call 2151 ms；审批请求 2258 ms；回复后 4 ms 收到 interaction_resolved；首个回复片段 13623 ms；turn_end 比响应早 8 ms |
| cancel：要求逐条列出 1 到 200 的数字，收到首个回复片段后发送 session/cancel | cancelled | 22.9 秒 | user_message_id_assigned，4 ms | 首个思考片段 3254 ms（共 206 个）；首个回复片段 18787 ms；cancel 写出后 21 ms 返回响应 |
| image：附带 8x8 纯红 PNG，问图片的颜色 | end_turn | 2.1 秒 | user_message_id_assigned，3 ms | 唯一的回复片段 1920 ms，回答正确 |
| reply：请只回复一个字 | end_turn | 2.1 秒 | user_message_id_assigned | — |

要点：

- 第一条 session/update（config_option_update 或 user_message_id_assigned）在 3 到 6 毫秒内到达，可以作为 Prompt_Acknowledgement；user_message_id_assigned 在 20 毫秒内到达，带 userMessageId，更能说明消息已被受理。
- 没有回显 user_message_chunk（用户消息只出现在回放与历史中）。
- turn_end 与 turn_completion 总比 prompt 的响应早 1 到 20 毫秒到达。Turn 仍以 prompt 的响应或错误结束（与设计一致）；turn_end 的 stopReason 也可能是 ACP 之外的 error（第一轮的额度失败）。
- 回复片段很碎：approval 的一句话分成 6 个片段，cancel 在 4 秒内收到 179 个片段。思考片段可能远多于回复片段，插件必须排除。
- 图片内容块被接受，模型能识别图片；之后的回放与历史中，用户消息会带完整的 base64 图片数据（见“session/load 与回放”）。

失败响应（第一轮实测，额度用尽，写出 prompt 后 2076 毫秒返回）见“-32000 错误的区分”；错误之前的更新序列与成功 Turn 相同，只是多了 display_error，turn_completion 的 status 为 failed，turn_end 的 stopReason 为 error。

夹具：`session_prompt_end_turn.json`、`session_prompt_cancelled.json`、`session_prompt_image.json`、`session_prompt_reply.json`、`session_prompt_usage_limit.json`；`inferred.json` 的 otherStopReasons。

## session/update 类型汇总（已实测）

| sessionUpdate | 关键字段 |
| --- | --- |
| user_message_chunk | 只在回放与历史中出现。content 为 `{type:"text", text}` 或 `{type:"image", data, mimeType}`（同一条消息的文本与图片各一条，messageId 相同）；`_meta.kiro` 有 messageId、timestamp、userMessageTag，回放中另有 replay |
| agent_message_chunk | content `{type:"text", text}`；实时更新的 `_meta.kiro` 有 executionId、turnId、replayId；回放与历史中为 agentMode、executionId、messageId、timestamp、turnId |
| agent_thought_chunk | 与 agent_message_chunk 相同；回放中也包含 |
| tool_call | toolCallId（形如 `run_command_toolu_<id>`）、title（例如 `Write hello to acpprobe.txt`）、kind（execute）、status（pending）、rawInput（command、description、run_in_background）、`_meta.kiro.toolOrigin`（default） |
| tool_call_update | 依次为 in_progress（两次，带 rawInput）与 completed。completed 带 title、rawInput、rawOutput（实时为 `{output, exitCode, message}`，回放中为字符串）与 content `[{type:"content", content:{type:"text", text}}]` |
| available_commands_update | availableCommands[{name, description, input{hint}, `_meta.kiro`{commandId, originalName, type, contextQuery, resource}}]，也会出现空数组 |
| config_option_update | configOptions（完整列表），模式变化也走这里 |
| current_mode_update | 没有出现 |
| session_info_update | 顶层 title（可选）；`_meta.kiro.kind` 见下表 |

session_info_update 的 kind：

| kind | 时机 | `_meta.kiro` 中的字段 |
| --- | --- | --- |
| user_message_id_assigned | prompt 受理后 | userMessageId |
| focus_update | 标题或状态变化 | title 与 focus.title（首条消息生成的标题，约 1.5 秒后到达），或 status 与 activity{turnActive, runningWorkflows, pausedWorkflows}；status 取值同 session/list |
| turn_start | Turn 开始 | turnId、executionId、messageId（`<executionId>-turn-start`）、timestamp、userMessageTag、boundarySource（observed）、turnStart |
| context_usage | 多次 | contextUsage.usagePercentage 等 |
| pending_interaction | 审批请求的同时（早 1 ms） | toolCallId、interactionType（tool_approval）、question（命令文本）、options、consentRound 与审批的 `_meta`（与 session/request_permission 相同） |
| interaction_resolved | 回复审批后 | toolCallId、outcome、selectedOption、consentRound、`_meta.kiro.consentOutcome`（一次性允许时为 `{scope:"invocation", applied:false}`） |
| turn_completion | Turn 结束前 | status（success、aborted、failed）、elapsedTime、promptTurnSummaries[{unit, unitPlural, usage, usedTools}]、executionId、turnId、requestIds |
| session_usage | Turn 结束前 | credits[{usage, unit, unitPlural}] |
| turn_end | 响应之前 | stopReason 与 turnEnd.stopReason、messageId（`<executionId>-turn-end`）、timestamp、boundarySource（实时为 observed） |
| display_error | 失败的 Turn（第一轮） | errorType、message、retryErrorType、displayError |

推测还有 steering_queued、steering_injected 与 steering_cleared（依据 kiro-cli 自带客户端）。未知的 sessionUpdate 类型与字段一律忽略。

## session/request_permission（已实测）

kiro-cli 发给客户端的入站请求（占位值）：

```json
{"sessionId":"sess_<uuid>","toolCall":{"toolCallId":"run_command_toolu_<id>","status":"pending","title":"echo hello > acpprobe.txt"},"options":[{"optionId":"accept","name":"Allow","kind":"allow_once"},{"optionId":"always-accept","name":"Always allow","kind":"allow_always"},{"optionId":"reject","name":"Deny","kind":"reject_once"},{"optionId":"always-reject","name":"Always deny","kind":"reject_always"}],"_meta":{"kiro":{"toolId":"run_command","command":"echo hello > acpprobe.txt","consent":{"capability":"shell","resource":"echo hello > acpprobe.txt","askType":"implicit","triggeringResource":"echo hello > acpprobe.txt","workspaceRoot":"<绝对路径>","scopes":["session","workspace","user"]},"consentRound":1,"askId":"pr-<uuid>","askKind":"tool_call_approval","requester":{"sessionId":"sess_<uuid>"}}}}
```

- 审批请求里的 toolCall.title 是命令文本，tool_call 更新里的 title 是 agent 写的说明，二者不同；按 toolCallId 关联。
- **consent 不含 persistableConsent**，而是用 scopes 列出可保存的范围；askType 为 implicit。
- 一次性允许的回复为 `{"outcome":{"outcome":"selected","optionId":"accept"}}`。推迟约 9 秒回复仍被接受，随后收到 interaction_resolved、tool_call_update（in_progress、completed）与回复片段。
- 中断时没有待处理的审批（cancel 场景不需要工具）；以 cancelled 回复审批（`{"outcome":{"outcome":"cancelled"}}`）与持久选择都没有实测。
- 持久选择（推测，源码）：选择 allow_always 或 reject_always 时，回复可在 outcome 之外附带 `"_meta":{"kiro":{"consent":{"scope","resource","workspaceRoot"}}}`。scope 取请求 scopes 中的值，省略时为 session；resource 省略时取请求的 triggeringResource；workspaceRoot 省略时取请求的值。askType 为 explicit 时 allow_always 不保存规则。
- autopilot 为 on（默认）时工具无需确认即执行，不会出现审批。

夹具：`session_request_permission.json`（请求与回复）、`session_prompt_end_turn.json`（完整 Turn）；`inferred.json` 的 persistentConsentReply 与 toolCallDenied。

## session/cancel（已实测）

通知，params 为 `{"sessionId"}`，没有响应。写出后 21 毫秒内对应的 session/prompt 以 `{"stopReason":"cancelled"}` 返回；在这之前到达 turn_completion（status 为 aborted，promptTurnSummaries 为空）与 turn_end（stopReason 为 cancelled）。cancel 之后没有再收到回复片段。

**被中断的请求留在上下文中（3.7.1 冒烟实测）**：cancel 只结束当前 Turn，被中断的用户消息仍在会话上下文中，下一轮回复可能先补答它。两轮冒烟测试中都出现过：中断“逐条列出 1 到 400”的 Turn 之后，在同一会话发送带图片的新问题，模型先数完 1 到 400，才回答图片的颜色。run.completed 的 summary 只有回复的前 600 个字符，所以冒烟的图片场景改为按历史流中该 Turn 的完整回复判断。插件不改写会话上下文，这一行为写入 README 的已知限制。

夹具：`session_prompt_cancelled.json`（含 session/cancel 通知）。

## _session/steer（推测，未公布）

kiro-cli 3.7.0 的 Extension_Method_List 不含 `_session/steer`，插件按设计不调用。kiro-cli 自带客户端的调用方式为：请求 `{"sessionId","message":"<文本>"}`，结果 `{"queued":true}`，或 `{"queued":false,"dropped":"<原因>"}`。

夹具：`inferred.json` 的 steer。

## _kiro/session/history（已实测）

请求为 `{"sessionId","beforeMessageId":"<消息 ID>","limit":<行数>}`。响应为 `{"updates":[...],"hasMore":<bool>,"oldestLoadedMessageId":"<消息 ID>"}`，窗口为空时没有 oldestLoadedMessageId。

- **必须带 beforeMessageId**：不带游标或游标未知时一律返回 `{"updates":[],"hasMore":false}`，与会话是否有内容、是否已加载无关（包括已完成 3 个 Turn 的会话）。这也是第一轮“失败的 Turn 不在 history 中”的真正原因。kiro-cli 自带客户端只用它翻看更早的用户消息。
- 返回的是游标之前的行，不含游标本身。用最近一次 turn_end 的 messageId 作游标，得到该 Turn 的 user_message_chunk、turn_start、agent_message_chunk、context_usage 与 turn_completion，不含 turn_end；用用户消息的 ID 作游标，得到更早的内容。
- limit 计的是持久化的行，不是 update 或 Turn；默认 50，上限 200（推测，源码）。窗口会对齐到消息边界，limit 为 2 时返回了 5 条 update。
- oldestLoadedMessageId 是窗口第一行的 ID，这一行可能不产生任何 update（例如会话元数据行）。翻页：以 limit 2 从 turn_end 向前取，第一页 5 条、hasMore 为 true、oldestLoadedMessageId 为用户消息 ID；以它为游标的第二页 0 条、hasMore 为 false。
- 元素是 sessionUpdate 对象，形状与回放相同但**不带** `_meta.kiro.replay`：user_message_chunk 带 messageId、timestamp 与 userMessageTag；agent_message_chunk 带 agentMode、executionId、messageId、timestamp 与 turnId；session_info_update 带 messageId 与 timestamp。history 与回放用同一个转换函数（源码），因此思考片段、工具调用与图片数据也会出现在 history 中（回放中已实测）。
- **不需要先加载会话**：在从未加载过该会话的全新进程中，带游标的 history 与已加载时结果相同；第一次调用约 105 毫秒（引擎在内存中按需载入会话，不回放、不取得占用），之后 1 到 5 毫秒。另一个进程的 Turn 进行中调用也成功（当时没有带游标，结果为空）。
- 游标只能从实时更新或 session/load 的回放中取得（每条 update 的 `_meta.kiro.messageId`，以及 turn_end 的 messageId）；session/list 不提供。因此插件无法只凭 history 读取一个从未在本进程中出现过的会话的最新内容。
- 推荐的读取方式：以 `_meta.kiro.replayLimit` 调用 session/load，回放给出最近的若干行，响应的 `_meta.replayWindow.oldestLoadedMessageId` 作为游标，再用 history 向前翻页（见下一节）。

夹具：`kiro_session_history.json`（新会话）、`kiro_session_history_with_turns.json`（已加载，含不带游标与带游标的翻页）、`kiro_session_history_unloaded.json`（未加载的全新进程，以及另一个进程的 Turn 进行中）。

## session/load 与回放（已实测）

请求为 `{"sessionId","cwd":"<session/list 记录的 cwd>","mcpServers":[]}`，可选 `"_meta":{"kiro":{"replayLimit":<行数>}}`。通常 10 到 120 毫秒返回；会话被其他进程占用时曾用 2047 毫秒。3.7.1 冒烟实测（2026-11-30）中，新启动的 kiro-cli 进程第一次 session/load 用了约 1.35 秒，原因未查明；同一天全量运行的 kiro-cli 进程建好第一个会话之后，send 回执（含按需的 session/load）约 40 到 50 毫秒。响应为 `{"modes","configOptions","_meta"}`，**不回显 sessionId**。`_meta` 的键有 agentMode、contextUsage、createdAt、executionTarget.kind、id、lastModifiedAt、memoryConfig、source、title、workspacePaths 与 kiro（loadTiming、presetStores、sessionRelationships、workflows）；带 replayLimit 且有更早的行时另有 `replayWindow{hasMore, remainingOlder, oldestLoadedMessageId}`。

回放：响应之前推送历史更新，每条在 update 内带 `_meta.kiro.replay: true`。完成 3 个 Turn 的会话回放了 25 条更新：每个 Turn 依次为 user_message_chunk（图片 prompt 另有一条 image 内容块，带完整 base64）、turn_start、tool_call 与 tool_call_update（含 pending_interaction 与 interaction_resolved）、agent_thought_chunk、agent_message_chunk（实时的多个片段合并为一条）、context_usage、turn_completion、turn_end，最后是 session_usage。同时推送的当前状态更新不带 replay 标记：响应之前有 config_option_update 与 focus_update，响应之后有 context_usage 与 available_commands_update。加载后 mode、model、autopilot 与标题都是最新值。

- replayLimit（正式探测 2，会话只有一个 Turn）：replayLimit 为 4 时回放了该 Turn 的 7 条更新，`_meta.replayWindow` 为 `{"hasMore":true,"remainingOlder":1,"oldestLoadedMessageId":"<用户消息 ID>"}`；以该 ID 为游标的 history 返回 0 条（剩下的一行是元数据）。窗口按行计数并对齐到消息边界（与 history 的 limit 相同）。
- **另一个进程的 Turn 进行中时加载，回放末尾带合成的收尾**：未完成的工具调用变为 `tool_call_update`（status failed，rawOutput 为 “This tool was interrupted before it reported a result, so it may or may not have taken effect.”，messageId 以 `-result-synthetic` 结尾），并追加 turn_end（stopReason cancelled，boundarySource 为 recovered，messageId 以 `-turn-end-synthetic` 结尾）。实际上该 Turn 在原进程中继续运行并以 end_turn 结束，这些合成更新不可信。
- 加载进程不会收到其他进程中正在进行的 Turn 的实时更新：审批待处理时加载后的 5 秒、输出期间加载后的 3 秒内都没有收到该 Turn 的片段或审批（同一时间原进程收到 179 个片段）。

插件可以把“load 尚未返回”与“`_meta.kiro.replay` 为 true”都视为回放：前者覆盖不带标记的远程回放，后者能识别响应之后仍在途的回放更新。

夹具：`session_load.json`（空闲会话的多次加载与完整回放）、`session_load_replay_limit.json`（replayLimit 与 replayWindow）、`session_load_during_turn.json`（Turn 进行中由另一个进程加载）。

## 会话占用（Session_Lease）与 session/close（已实测）

kiro-cli 用 `~/.kiro` 下的租约文件协调多个进程。实测（ACP 行为，以及各进程 kiro.log 中的 `session.lease.*` 事件）：

| 场景 | 结果 |
| --- | --- |
| p1 新建会话 A | p1 取得 A 的占用，一直持有到 session/close 或进程退出，Turn 结束后也不释放 |
| p1 的 Turn 审批待处理时，p2 对 A 调用 session/load | 成功（16 ms），p2 的日志记录 `opened_unheld`（持有方为 p1）；p2 得到带合成收尾的回放，之后 5 秒没有收到实时更新；p2 的 history、session/close 正常；p1 没有收到因 p2 加载、关闭或退出而产生的任何消息；p2 退出后 p1 以一次性允许回复审批，Turn 正常以 end_turn 结束 |
| p1 的 Turn 正在输出时，p3 对 A 调用 session/load | 成功（115 ms），同样 `opened_unheld`；3 秒内没有收到 p1 的输出；p1 的 Turn 不受影响，随后被 cancel 正常中断 |
| p1 空闲时，p3 加载 A | 成功，`opened_unheld` |
| p1 完成 Turn 后（仍持有），p6 加载 A 再发 prompt | 加载成功；重命名成功；prompt 在 12 ms 内被拒：SessionHeldElsewhereError（-32000），message 中写明持有方的 clientInfo 名称与 pid，**不调用模型、不产生 Turn** |
| p1 对 A 调用 session/close 后，p3 再加载 A | 成功，p3 取得占用 |
| 所有进程退出后，新进程加载 A | 第一次就成功，取得占用 |

结论：

- 冲突发生在写入（session/prompt）时，不在 session/load 时。加载已被占用的会话总是成功，只是得不到占用，也收不到原进程的实时更新。
- 占用属于最先打开会话（session/new 或 session/load）的进程，持续到该进程 session/close 或退出。插件新建或加载的会话，在插件关闭它之前，其他 kiro-cli 进程不能在其中发 prompt；Kiro IDE 是否使用同一套租约没有测试（为避免触碰用户会话）。
- 持有方的 clientInfo 名称会出现在其他客户端看到的错误信息中，插件的 clientInfo 名称应保持为可读的 prism-plugin-kiro。
- 释放方法：标准 session/close（sessionCapabilities.close），参数为 `{"sessionId"}`，返回 `{}`；没有相关的扩展方法。`_kiro/session/rename` 不需要占用；删除被其他进程占用的会话没有测试。
- history 读取不取得占用（见上一节）。

夹具：`session_prompt_held_elsewhere.json`（被拒的 prompt）、`session_load_during_turn.json`、`session_load.json`、`session_close.json`。

## _kiro/session/rename（已实测）

请求为 `{"sessionId","title"}`（kiro-cli 自带客户端还会传可选的 sessionSource），4 到 8 毫秒返回。响应为 `{"success":true}`。随后推送 `_kiro/sessions/changed`（upserted 含 title 与 updatedAt）与 session_info_update（顶层 title，`_meta.kiro.kind` 为 focus_update，带 focus.title）。session/list 随即返回新标题。

- 在从未加载过该会话的全新进程中调用同样成功，重新加载后标题为新值。
- 会话被其他进程占用时调用同样成功，持有方的 session/list 随即显示新标题。

夹具：`kiro_session_rename.json`（已加载、未加载、被其他进程占用）。

## session/delete 与 _kiro/session/delete（已实测）

- 标准 session/delete：请求为 `{"sessionId"}`，响应为 `{}`；sessionCapabilities.delete 已公布。
- `_kiro/session/delete`：请求为 `{"sessionId"}`（kiro-cli 自带客户端还会传可选的 sessionSource），响应为 `{"success":true}`。
- 两者都能删除本进程已加载的会话，也能删除从未在本进程加载过的会话，都在 35 毫秒内返回。删除后推送 `_kiro/sessions/changed`（deleted 含该 ID），session/list 不再返回该会话。

夹具：`session_delete.json`、`kiro_session_delete.json`。

## 其他通知（已实测）

以下通知在 session/new、session/load、session/prompt 等调用前后到达，插件全部忽略即可。

| 方法 | params 顶层键 | 说明 |
| --- | --- | --- |
| `_kiro/sessions/changed` | upserted[]、deleted[] | upserted 的元素含 sessionId 与发生变化的字段（title、status、updatedAt、cwd、source、executionTarget 等），deleted 为会话 ID。只发给造成变化或加载了该会话的进程，status 只来自本进程：p1 的 Turn 期间 p1 收到 in_progress、waiting_on_user、idle，p2 加载时收到的是 idle。不能代替 session/list 轮询 |
| `_kiro/mcp/status` | sessionId、servers[] | MCP 服务器状态快照 |
| `_kiro/governance/state` | sessionId、features、gateway、isEnterprise | |
| `_kiro/sandbox/status` | sessionId、status | |
| `_kiro/tools/didChange` | sessionId、tags[] | |
| `_kiro/powers/items_changed` | sessionId、status、powers[] | |
| `_kiro/progressive_context/items_changed` | sessionId、status、items[] | |
| `_kiro/steering/documents_changed` | sessionId、status、documents[] | |
| `_kiro/policy/changed` | sessionId、status、presetStores[] | |
| `_kiro/memory/syncStatus` | state | |

夹具：各方法夹具的 notifications 中都有；`_kiro/*` 通知只保留顶层键与取值类型（`_kiro/sessions/changed` 保留结构）。

## V2 agent 配置自动升级（已实测）

`kiro-cli settings chat.enableAutoAgentUpgrade` 返回 “No value associated with chat.enableAutoAgentUpgrade”，即未设置、按默认处理。探针没有修改该设置。所有 `acp --agent-engine=v3` 启动的 stderr 都只有提权警告，没有与升级相关的输出，无法从 ACP 观察到是否升级过 V2 配置。

## 与设计假设的差异

检查点 6 已对每一项作出决定，“状态”列给出结论，详细内容见下一节“检查点 6 的决定”（D1–D10）。需求、设计与任务已据此修改。

| # | 设计假设 | 实测 | 建议 | 状态 |
| --- | --- | --- | --- | --- |
| 1 | Initialize_Result 的 agentInfo 提供 CLI 版本 | 没有 agentInfo | actual_version 改用 `kiro-cli --version` 的输出（找到程序后执行一次并缓存） | 已决定：actual_version 取 `kiro-cli --version` 的输出，找到程序后执行一次并缓存 |
| 2 | session/load 遇到 Session_Lease 冲突时返回 session_in_use（R9.4、R17.8） | load 从不冲突；冲突在 session/prompt 时以 SessionHeldElsewhereError 返回，不调用模型 | 按 `data.errorType` 把该错误映射为 session_in_use，中文提示先在其他 Kiro 客户端关闭该会话；R9.4 的触发点改为 prompt；历史流读取不会遇到冲突，R17.8 的 retryable 分支不会触发 | 已决定（D1）：prompt 返回 SessionHeldElsewhereError 时映射为 session_in_use，提示持有方名称（不含 pid），并关闭插件一侧的会话；R17.8 保留为防御代码 |
| 3 | 释放占用的方法未知；插件加载过的会话是否一直被占用待确认 | 插件新建或加载的会话由插件进程持有，直到 session/close 或进程退出；期间其他 kiro-cli 进程不能在其中发 prompt | 插件发起的 Turn 结束后对该会话调用 session/close（需要时再加载）；只为读取而加载的会话读完立即关闭；adapter.close 时关闭全部会话。关闭时机（立即关闭，还是空闲一段时间后关闭）需决定；Kiro IDE 是否受同一套租约约束未测 | 已决定（D2）：插件空闲时不持有占用，Turn 结束、读取或动作完成后立即 session/close，每次 send 按需重新加载 |
| 4 | 忙会话通过 `_session/steer` 投递 | `_session/steer` 未公布 | 忙会话的 send 一律返回 session_busy；resolveApproval 的 Input 不能投递（R16.6 不会触发） | 已决定（D10）：忙会话的 send 返回 session_busy；审批的补充说明不发送，仍按所选动作回复并记录中文日志 |
| 5 | 推理强度经 configId 为 effortLevel 的配置项切换 | 3.7.0：没有 effortLevel 配置项，所有模型 hasEffort 为 false。3.7.1（冒烟）：effortLevel 按模型出现 | 代码按 Option_Catalog 省略相关控件；Manifest 中 runtime_controls.native.reasoning 是否仍声明为 stable | 已决定（D3）：保留 reasoning: stable，只有存在 effortLevel 配置项时才给出推理强度选项与 reasoning.switch；草稿的推理强度见“后续决定”的 D11 |
| 6 | `_kiro/configuration/getState` 可刷新 Option_Catalog | 只有内存、模型回退、workflow 等设置与资源 | Option_Catalog 只来自 session/new、session/load 与 config_option_update；没有任何会话时草稿没有可用的目录 | 已决定：Option_Catalog 只来自 session/new、session/load 与 config_option_update，没有任何会话时草稿控件省略，插件不调用 getState |
| 7 | 模式变化经 current_mode_update 通知 | 只有 config_option_update（mode 配置项） | Option_Catalog 同时读取 modes 与 category 为 mode 的配置项 | 已决定：模式目录同时读取 modes 与 category 为 mode 的配置项，不写死模式列表 |
| 8 | Vibe/Spec 两态，Spec 对应 quick-spec | 模式有 vibe、spec、quick-spec、bug-fix、plan、autonomous 及 agent 资源提供的模式 | 例如当前模式属于 spec 或 quick-spec 时 plan_mode.enabled 为 true，plan.set 为 true 时切到 quick-spec、为 false 时切到 vibe；其他模式如何显示另定 | 已决定（D4）：spec 或 quick-spec 时计划模式开启，其他模式为关闭；plan.set(true) 切到 quick-spec（没有时用 spec），plan.set(false) 切到 vibe |
| 9 | Active 当且仅当有 Active_Turn 或 status 不是 idle（R8.4） | status 有 idle、in_progress、waiting_on_user、failed，且只反映本进程：其他进程的 Turn 显示为 idle | Active 仅在有插件发起的 Active_Turn，或 status 为 in_progress、waiting_on_user 时为 true；无法知道其他客户端是否正在运行 | 已决定（D5）：Active 仅在有插件发起的 Active_Turn，或 status 为 in_progress、waiting_on_user 时为 true；限制写入 README |
| 10 | 认证错误可直接识别 | 额度、会话占用与认证错误都是 -32000 | 按 data.errorType 区分（见“-32000 错误的区分”）；额度错误映射为 run.failed 并用中文说明，是否同时反映到诊断 | 已决定（D6）：按 data.errorType 区分；额度错误为 run.failed 并用中文说明，不进诊断；认证错误使诊断变为 needs_configuration |
| 11 | 工具调用会触发审批 | autopilot 默认为 on，工具无需确认即执行；改为 off 后 shell 命令触发审批 | 可考虑把 autopilot 作为 Hub 的 permission 控件；真实冒烟测试需先把测试会话的 autopilot 设为 off | 已决定（D7）：autopilot 作为 Hub 的 permission 控件，Manifest 声明 permission: stable；冒烟的审批场景先把测试会话设为 Supervised |
| 12 | session/prompt 的内容字段 | 字段名为 prompt；成功响应只有 stopReason | 按 prompt 实现 | 已决定：内容字段名为 prompt，成功响应只读 stopReason |
| 13 | 会话 ID 为 UUID | 形如 `sess_<uuid>` | 不对格式做假设，原样传递 | 已决定：会话 ID 原样传递，不对格式做假设 |
| 14 | 历史优先用 `_kiro/session/history`（R17.1） | history 必须带 beforeMessageId 才有内容；游标只能从回放或实时更新取得，读取不需要加载 | readHistoryStream：以 `_meta.kiro.replayLimit` 调用 session/load 得到最近的行与 replayWindow 游标，用 history 向前翻页，读完关闭会话（受 #3 约束）；verifyVisibility 同理 | 已决定（D8）：以 replayLimit 加载取得游标，再用带 beforeMessageId 的 history 翻页，读完按 D2 关闭；verifyVisibility 同理 |
| 15 | 持久同意的回复条件是请求带 persistableConsent 为 true（R16.5） | 请求的 consent 不含 persistableConsent，而是 scopes（session、workspace、user）与 askType | 选择 allow_always 或 reject_always 时直接回复，不附带 consent（引擎默认 session 范围与请求的 resource、workspaceRoot），或附带原值不变的 resource、workspaceRoot 与 scopes 中的一个 scope；持久回复未实测 | 已决定（D9）：持久选项只回复 outcome，不附带 consent 元数据 |
| 16 | 回放中的 turn_end 表示 Turn 的真实结果 | 另一个进程的 Turn 进行中时加载，回放末尾带合成的工具失败与 cancelled（boundarySource 为 recovered，messageId 以 `-synthetic` 结尾） | 历史流与详情不把 recovered 的收尾当成真实结果，按“可能仍在其他客户端进行”显示 | 已决定（D8）：跳过合成收尾，该 Turn 显示为“可能仍在其他客户端进行” |
| 17 | 审批只经 session/request_permission 通知 | 另有 session_info_update 的 pending_interaction 与 interaction_resolved | 可用 interaction_resolved 确认 approval.resolve；不依赖它们 | 已决定：interaction_resolved 可用于确认 approval.resolve，审批状态不依赖它 |
| 18 | 图片附件只出现在 prompt 中（R11.7） | 回放与历史中的用户消息带完整 base64 图片 | 历史流与事件中删去 data，只保留 name、mime_type 与 kind=image，并计入 2 MiB 预算 | 已决定（D8）：历史流与事件中删去图片数据，只保留 name、mime_type 与 kind=image，并计入 2 MiB 预算 |

## 检查点 6 的决定

用户授权由交付流程决定上表各项的处理方式，结论如下。

- **D1 会话占用冲突（#2）**：冲突发生在 session/prompt，按 `data.errorType` 为 SessionHeldElsewhereError（-32000）识别，映射为 session_in_use。中文提示为“该会话正由其他 Kiro 客户端（<持有方 clientInfo 名称>）打开，请先在那边关闭该会话，或在 Prism 中新建会话”，不展示 pid。被拒后插件对该会话调用 session/close，关闭自己一侧的句柄。需求中会话占用冲突的触发点改为 prompt；历史流的 retryable 分支保留为防御代码（实测历史读取不会冲突）。
- **D2 释放占用（#3）**：插件空闲时从不持有占用。插件发起的 Turn 结束后（prompt 响应或错误到达、终态事件已推送、待处理审批已以 cancelled 收敛）立即 session/close；只为读取而加载的会话（历史流、verifyVisibility、需要加载才能执行的切换动作）用完立即关闭；新建的会话（startSessionWithMessage、草稿启动）在首个 Turn 结束后关闭；adapter.close 关闭全部会话。每次 send 按需重新加载（实测 10–120 ms）。插件有 Active_Turn 的会话不因读取而关闭。README 的已知限制写明：Prism 发起的任务进行中，Kiro IDE 与 Kiro CLI 不能在该会话发消息；会话在其他 Kiro 客户端打开时 Prism 返回 session_in_use；Kiro IDE 是否使用同一套占用机制未测。
- **D3 推理强度（#5）**：Manifest 保留 `runtime_controls.native.reasoning: stable`。Hub 对 stable 种类原样透传插件给出的 current_reasoning 与 reasoning_options；只有 Option_Catalog 中有 effortLevel 配置项时，插件才给出这些选项与 reasoning.switch，否则省略，Panel 不显示可选项。3.7.1 起 effortLevel 按模型出现，草稿的处理见“后续决定”的 D11。
- **D4 模式映射（#8）**：当前模式为 spec 或 quick-spec 时 plan_mode.enabled 为 true，为其他模式（plan、bug-fix、autonomous 或 agent 资源提供的模式）时为 false。plan.set(enabled=true) 切到 quick-spec，会话未公布 quick-spec 时用 spec，两者都没有则不提供 plan_mode；plan.set(enabled=false) 切到 vibe，未公布 vibe 时不提供该动作。当前为其他模式时，plan.set(true) 同样切到 quick-spec。草稿控件按同一规则映射。模式目录同时读取 modes 与 category 为 mode 的配置项（#7），不写死模式列表。
- **D5 Active 判定（#9）**：listSessions 中 Active 仅在插件对该会话有 Active_Turn，或 session/list 的 status 为 in_progress、waiting_on_user 时为 true。status 只反映本进程，无法知道其他客户端是否正在运行，这一点写入已知限制。会话目录中显示的运行状态（会话提示 metadata 中的 status）见“后续决定”的 D13。
- **D6 -32000 错误（#10）**：按 `data.errorType`（没有 data 时按 message）区分。UsageLimitReachedError 映射为 run.failed，中文说明“Kiro 账户本月用量已达上限，请升级套餐或下月再试”，不进诊断（诊断保持 ready）。SignInRequiredError 与令牌无效映射为诊断 needs_configuration，detail 提示在终端运行 `kiro-cli login`，对应操作返回中文错误。SessionHeldElsewhereError 见 D1。
- **D7 权限控件（#11）**：新增范围，使工具审批能在 Prism 中使用。Manifest 增加 `runtime_controls.native.permission: stable`。permission_options 来自会话 configOptions 中 id 为 autopilot 的配置项（on 为“自动执行（Autopilot）”，off 为“修改前请求审批（Supervised）”），current_permission 取 currentValue，动作 permission.switch 调用 session/set_config_option（configId 为 autopilot）。会话没有该配置项时省略。草稿在目录中有该项时提供权限控件，在 session/new 之后、首个 prompt 之前用 session/set_config_option 应用；插件不改变 Kiro 的默认值。目标不在选项中时返回 control_target_stale。真实冒烟的审批场景先把测试会话设为 Supervised，冒烟同时覆盖权限切换。
- **D8 历史流（#14、#16、#18）**：readHistoryStream 与 verifyVisibility 以 `_meta.kiro.replayLimit` 调用 session/load，取得最近的行与 replayWindow 游标，再用 `_kiro/session/history`（必须带 beforeMessageId）向前翻页，直到凑够所需 Turn 或 hasMore 为 false，读完按 D2 关闭。回放只用于重建状态。跳过合成收尾（boundarySource 为 recovered，或 messageId 以 `-synthetic` 结尾），该 Turn 显示为“可能仍在其他客户端进行”。历史与事件中的图片只保留 name、mime_type 与 kind=image，删除 base64，并计入 2 MiB 预算。
- **D9 持久同意（#15）**：请求的 consent 不含 persistableConsent。用户选择 allow_always 或 reject_always 时，只回复 `{"outcome":{"outcome":"selected","optionId":"<所选>"}}`，不附带 consent 元数据，由引擎采用默认的 session 范围与请求中的 resource、workspaceRoot。
- **D10 steer 未公布（#4）**：忙会话的 send 一律返回 session_busy。resolveApproval 带非空 Input 而 steer 未公布时，仍按所选动作回复审批，并记录中文日志“Kiro 不支持在任务进行中追加消息，补充说明未发送，请在任务结束后再发送”。SDK 的 resolveApproval 只返回错误，Hub 也不读取响应载荷，因此无法在返回结果中说明。

其余各项按表中建议实现：#1 actual_version 取 `kiro-cli --version` 的输出（找到程序后执行一次并缓存）；#6 Option_Catalog 只来自 session/new、session/load 与 config_option_update，没有任何会话时草稿控件省略；#7 见 D4；#12 内容字段名为 prompt；#13 会话 ID 原样传递；#16、#18 见 D8；#17 interaction_resolved 可用于确认 approval.resolve，但不依赖它。

## 后续决定

检查点 6 之后，真实冒烟测试（kiro-cli 3.7.1）、Hub 0.1.24 的本地安装验证、开启远程访问后对 Hub 日志的观察，以及 Prism Panel 的端到端检查，又带来五项决定（D11–D15），需求、设计与任务已据此修改。

- **D11 草稿的推理强度**（依据：冒烟测试。3.7.1 按模型公布 effortLevel，插件只知道最近一次 Option_Catalog 中当前模型的推理强度取值；`_meta.kiro.effortLevel` 没有测试）：
  - 草稿的有效模型是用户在草稿中明确选择的模型；没有选择时，取最近一次目录的当前模型。
  - 只有当有效模型等于最近一次目录的当前模型，并且这份目录有 effortLevel 时，草稿才提供推理强度选项与 reasoning.switch。
  - 草稿的模型换成另一个模型时，清除已选的推理强度；新的有效模型不等于最近一次目录的当前模型时，同时省略该控件。
  - session/new 的 `_meta.kiro` 只传 modeId 与 modelId，不传 effortLevel。
  - 新建会话后、首个 prompt 之前，如果新会话的 configOptions 有 effortLevel 且所选取值在其中，就用 session/set_config_option（configId 为 effortLevel）应用；新会话不支持该取值或调用失败时不应用，记录一条中文警告，照常发送首条消息。
- **D12 冷启动 probe**（依据：Hub 0.1.24 安装验证。Hub 开启远程访问时只 probe 一次，超时 15 秒，插件不可用时开启失败；Hub 在每次操作前也会 probe。probe 不等待的话，首次开启远程访问与 Hub 重启后的第一条消息都会因诊断仍是 connecting 而失败）：
  - 首次启动或重启正在进行时（还没收到 Initialize_Result，或确认连接的 session/list 还没完成），probe 最多等待 5 秒，等诊断离开 connecting 再返回。实测 initialize 在 0.9 到 2.6 秒内返回（3.7.1 冒烟中约 1.2 秒），通常能在 5 秒内就绪。
  - 诊断已是 ready、硬失败（例如未找到 kiro-cli）与退避等待期间，照旧立即返回；probe 的总上限仍为 10 秒。
- **D13 刷新类事件改用 session.info**（依据：为 Kiro 开启远程访问后观察 Hub 0.1.24 的日志，再对照 Hub 0.1.24 的源码）：
  - 现象：插件对订阅的会话每 25 秒左右轮询一次 session/list，发现会话有更新（例如该会话正在 Kiro IDE 中活跃）就推送 session.updated，summary 为“Kiro 会话已更新”。Hub 把这类事件当作对话消息转发，Panel 中这个会话每 25 秒左右多出一条消息；当天的 Hub 日志记录了 100 条这样的事件。
  - 依据（Hub 0.1.24 源码，都在 internal/bridge/ 下）：reverse_sync.go 的 handleEvent（会话事件的处理在约 431–534 行）对每个事件都先应用 payload 中的 detail_snapshot 与 session_hint（publishWatcherProjection），然后只屏蔽 type 为 session.info 的事件（约 760 行的 shouldSuppressConversationEvent），其余事件都作为对话事件发给 Panel。消息文本依次取 payload 的 text、delta、message、content、item，都没有时用 summary（router.go 约 2408 行的 assistantTextFromEvent）。session_hint 由 reverse_sync.go 约 632 行的 indexHintFromPluginEvent 解析，metadata 也取自提示，然后整条替换会话目录中的条目（snapshot_publisher.go 的 PublishIndexHint）。目录状态只读 metadata 的 status，其次 task_status（conversation_index.go 约 238 行）：waiting_approval 为待审批，running 或 waiting 为运行中，其余为空闲。
  - 决定：
    1. 只用来刷新 Hub 目录条目或缓存详情、不带新对话内容的事件，type 改为 session.info，status、summary 与 payload 不变。涉及的事件：轮询发现的标题、updatedAt 或 status 变化（包括推送删除之后会话又出现在列表中）；没有已受理的插件 Turn 时的目录变化（模式、模型、推理强度或权限设置变化，包括 session/load 之后的变化）；prompt 未被受理（加载失败或超时，或在受理之前返回错误）之后的详情刷新；切换成功之后的详情刷新；重命名。
    2. 以下事件保持原类型：Turn 的进度（run.started，以及回复片段与工具步骤的 session.updated）；Turn 进行中（已受理、带 run_id）的目录变化与刷新，仍为 session.updated，已有回复时 payload.text 带截至此刻的回复，避免 Hub 的转发路径（router.go 的 handleNativeEvent）用 summary 覆盖已经显示的流式回复；run.*；approval.*；session.deleted。
    3. session_hint 带 metadata，内容与 listSessions 的 NativeSessionHint.Metadata 相同（agent_mode、source、status），由同一个函数生成。提示不带 metadata 时，每个带提示的事件都会清掉目录条目中 listSessions 给出的 agent_mode、source 与 status，会话列表的状态随之来回跳。终态事件的 status 按 Turn 结束之后的状态给出，不计 Turn 进行中读到的 in_progress，也不计该 Turn 仍待收敛的审批。
    4. 会话提示的 status：插件对该会话有待处理的审批时为 waiting_approval；否则插件有 Active_Turn，或 Kiro 报告的 status 为 in_progress、waiting_on_user 时为 running；其余情况不设，Hub 显示为空闲。与之前相比只改了一处：Kiro 的 waiting_on_user 以前映射为 waiting_approval，现在映射为 running。waiting_approval 只按插件记录的待处理审批给出，因为 Prism 只能回复这些审批；status 只反映插件自己的 kiro-cli 进程（见“session/list”），Kiro 报告 waiting_on_user 而插件没有记录待处理的审批时（例如审批刚回复或刚收敛，列表还没有反映），Prism 没有可以回复的审批，因此显示为运行中，与 Active 的判定一致。listSessions 的 Active 规则（D5）不变。
    5. 订阅队列积压时，session.info 与带 session_hint 的 session.updated 一样尽量保留，先丢弃最旧的进度事件。
  - 验证：一致性驱动全程检查收到的 Plugin_Event，不得有既无 text 又无 run_id 的 session.updated；切换与重命名之后的刷新事件应为 session.info。real_smoke.py 对这两类刷新同样检查 session.info。
- **D14 详情不填写 conversation_id**（依据：Panel 端到端检查，再对照 Hub 0.1.24 的源码，都在 internal/bridge/ 下）：
  - 现象：Panel 端到端检查的 6b 中计划模式开关无效。Panel 发出 plan.set（HTTP 202），Hub 四次都以 `control_target_stale: current plan_mode detail unavailable` 拒绝，请求没有到达插件；插件推送的详情中 plan_mode 本身是对的。
  - 根因：detail_snapshot.go 的 canonicalDetailSnapshot 取 firstNonEmpty(插件详情的 conversation_id, Prism 会话 ID)，DetailSnapshotStore.PutForRuntime 以结果作详情缓存的键；router.go 的 validateGoalPlanControl 按 Prism 会话 ID 调 GetForRuntime 读缓存。插件把 conversation_id 设为 Kiro sessionId，缓存键因此是 sessionId，plan.set 的校验取不到详情。审批与模型、推理强度、权限切换没有受影响：审批取不到缓存时会重新读取详情，切换不校验缓存。
  - 决定：Detail_Snapshot（readDetail 的返回值、事件中的 detail_snapshot 与 controlSession 的 Details）不含 conversation_id，由 Hub 填入 Prism 会话 ID 并以它作缓存的键（Codex 插件同样不填）。
  - 连带修复：修复后缓存会命中，Hub 不再调用 readDetail（query_remote.go 的 getConversationDetail），详情只由事件中的 detail_snapshot 与 controlSession 的 Details 刷新，而且每份都与缓存合并：插件给出的键（包括 null 与空列表）覆盖旧值，省略的键沿用旧值。为了不让旧值留在缓存中：
    1. approval 总是给出，没有待处理审批时为 null；run 总带全部字段，其中 approval_request_id 在没有待处理审批时为空串，started_at 在不运行时为 0，updated_at 为构造时刻。
    2. 得到过会话的 Option_Catalog 时，目录中没有的类别显式清空：current_model、current_reasoning、current_permission 与 plan_mode 为 null，model_options、reasoning_options 与 permission_options 为空列表，切换动作不列出；从未得到目录时这些键都省略。例如换到不公布 effortLevel 的模型后，缓存不再留下旧的推理强度。草稿控件不与缓存合并，缺少的类别仍然省略。
    3. 终态事件的详情按 Turn 结束之后的状态给出，不计该 Turn 随即以 cancelled 收敛的审批，标题与 session_hint 一致（插件的 internal/adapter/detail.go 中的 detailSnapshotAfterTurn）。Hub 的转发路径（router.go 的 waitForNativeRun）与反向同步（reverse_sync.go）并发写缓存，终态事件可能晚于 approval.resolve 写入；终态事件带着这些审批时，缓存会停在等待审批，validateForwardSend 随后拒绝该会话的每条新消息。
    4. 轮询发现变化的 session.info 带 detail_snapshot，其他 Kiro 客户端改的标题也能刷新缓存的详情。
  - Hub 依据缓存做三项校验（router.go）：validateForwardSend 在缓存中有待处理审批时拒绝新消息；validateApprovalAction 按缓存校验审批，只有缓存未命中时（resolveApprovalAction）才重新读取详情；validateGoalPlanControl 按缓存校验 plan.set 的目标。DetailSnapshotStore 在 Hub 进程的内存中，没有过期时间与容量上限，只在插件 reload 时清空（snapshot_publisher.go 的 InvalidatePluginRuntime 调用 ResetPlugin）；插件进程崩溃后，Hub 重新启动插件进程（Hub 的 internal/plugin/process_adapter.go 中的 ensureRuntime），不清缓存。
  - 残余风险（写入 README 的已知限制第 15、16 条）：
    - 插件进程意外重启后，Hub 缓存保留旧详情，直到下一个带详情的事件。旧详情含待处理审批时，Hub 拒绝新消息；做一次切换操作或重启 Hub 可以恢复。
    - 插件与 Hub 都没有会话标题时，Panel 可能显示原生会话 ID 作标题。
  - 验证：internal/adapter/detail_hub_cache_test.go 模拟 Hub 0.1.24 的详情缓存与校验，覆盖计划模式开关、缓存中的旧值、终态事件与 approval.resolve 的两种写入顺序，以及轮询事件；一致性驱动检查详情不含 conversation_id。
- **D15 合并回复进度事件**（依据：Panel 端到端检查，再对照 Hub 0.1.24 的源码，都在 internal/bridge/ 下）：
  - 现象：Panel 端到端检查的 s11 中，一轮 1091 个字符的回复，插件在 1.1 秒内推送约 587 个 session.updated（running）进度事件，载荷约 0.5 MB。每个事件都带截至当时的回复文本（至多 600 个字符），超过 600 个字符之后各事件的文本完全相同。Panel 的渲染比实际进度晚约 7 秒，中断请求比点击晚约 6 秒到达 Hub。
  - 依据：对 Panel 发起的运行，router.go 的 waitForNativeRun 另开一个订阅并调用 waitForRun；handleNativeEvent 为每个进度事件写一行数据库（insertEvent），发一条对话事件（emitConversationEvent）与一条任务事件（emitTaskEvent）。对话事件中助手消息的 ID 在同一次运行中固定为 `assistant:<request_id>`，正文取 payload.text（没有时取 summary）整段替换（conversation_events.go 的 buildConversationEventEnvelope），不是增量；终态由 handleWaitResult 处理。Hub 不依赖逐片段的事件，合并只少了中间状态。
  - 决定：同一会话的回复片段进度事件（不带工具步骤、detail_snapshot 与 session_hint 的 session.updated）合并推送（插件的 internal/adapter/subscribe.go 中的 publishReplyProgress）：
    1. 静默之后的第一条立即推送，并开始 200 毫秒的窗口；窗口内只保留最新的一条。窗口结束时，如果有待推送的一条，且可见内容（type、status、summary 与 payload，忽略事件 ID 与 CreatedAt）与上次推送的不同，就推送它并开始下一个窗口，否则丢弃它并回到静默。因此每个窗口至多一条，回复的变化最晚在 200 毫秒后推出，仍满足需求 13.1 的 1 秒上限；只有回复片段的 Turn，回复进度事件至多 2 + floor(时长 / 200 ms) 条。
    2. 同一会话的其他事件（包括轮询的 session.info、session.deleted 与终态事件）推送之前，先推出待推送的那条，同一会话的事件顺序不变。
    3. run.started、工具步骤、审批、run.* 与目录事件不合并，工具步骤的状态变化一个不丢。
    4. 终态事件推送之后，该 Turn 的回复进度一律丢弃；会话的最后一个订阅结束或 adapter.close 时，丢弃待推送的那条并停止窗口。
    5. Live 历史流不变：history.go 已按流节流（historyLiveInterval 为 200 毫秒，可见内容没有变化时不推送，Turn 结束时立即推送），没有逐片段推送。
  - 验证：internal/adapter/subscribe_coalesce_test.go 在手动时钟上检查 300 个片段的突发恰好产生 2 条回复进度事件（静默之后的第一条与终态之前推出的一条），以及窗口、内容比较、其他事件之前先推出、终态之后不再推送、退订与关闭时丢弃、多会话互不影响。一致性驱动新增第 9 步“回复片段的突发”（驱动共 21 步）：会话 A 收到 300 个没有间隔的回复片段，回复进度事件少于片段数且不超过 2 + 耗时/200 毫秒条，文本只增不减，终态之前的最后一条是完整回复。

“Kiro CLI 3.8.0 复核”一节“留到下一个检查点的事项”中，第 1 项已经改了插件的历史组装（见该项的“处理”）；第 2、3 项不需要改代码，已作为已知限制写入 README（第 18、19 条）；补测中发现的 Panel 不显示历史步骤与外部新建会话的延迟见第 20、21 条。

## 夹具清单与格式

`conformance/fakeacp/testdata/` 中的实测夹具按方法命名（`session/new` 对应 `session_new.json`，`_kiro/session/history` 对应 `kiro_session_history.json`，依此类推），场景夹具在方法名后加场景：

| 夹具 | 来源 | 内容 |
| --- | --- | --- |
| initialize、session_list、kiro_configuration_getState、session_new、session_set_config_option、session_set_mode、session_close、session_delete、kiro_session_delete、kiro_session_history、session_load、process_lifecycle | 正式探测 1 | 按方法 |
| session_prompt_end_turn | 正式探测 1 | 带审批的成功 Turn；审批待处理期间另一个进程加载同一会话 |
| session_prompt_cancelled | 正式探测 1 | 中断的 Turn，含 session/cancel |
| session_prompt_image | 正式探测 1 | 图片 prompt |
| session_request_permission | 正式探测 1 | 审批请求与一次性允许的回复 |
| session_load_during_turn | 正式探测 1 | Turn 进行中由另一个进程加载、观察、读历史与关闭 |
| session_prompt_reply、session_prompt_held_elsewhere、session_load_replay_limit、kiro_session_history_with_turns、kiro_session_history_unloaded、kiro_session_rename | 正式探测 2 | 最小 Turn；被占用会话的加载、重命名与被拒的 prompt；replayLimit；带游标的历史；三种重命名 |
| session_prompt_usage_limit | 第一轮 | 额度用尽的失败 Turn |
| inferred | 推测 | 没有实测的形状 |

实测夹具的结构：

```json
{"method":"session/new","scenario":"<场景说明，按方法分组时省略>","status":"已实测","kiroVersion":"3.7.0","source":"...","exchanges":[{"step":"p1.session_new","proc":"p1","kind":"call","advertised":true,"outcome":"ok","elapsedMs":97,"request":{},"result":{},"error":{},"notifications":[],"notificationsAfterResponse":[]}]}
```

- kind 为 call（请求）、notify（通知）、reply（对入站请求的回复，request 为 kiro-cli 发来的参数）或 background（不在任何请求窗口内的通知）。
- notifications 是响应之前到达的完整 JSON-RPC 消息，notificationsAfterResponse 是响应之后、收尾窗口内到达的消息。
- 进程名：p1 为主进程；p2、p3 是在 Turn 进行中及空闲时加载同一会话的其他进程；p4 是不加载会话就读取历史、重命名与删除，最后重新加载的全新进程；p6 是会话被占用时发 prompt 的进程。
- 脱敏规则：会话 ID 换成 `sess_0000000N-0000-4000-8000-00000000000N`（会话 A 为 1，会话 B 为 2，其余为合成会话）；工作目录换成 `/workspace/project`，合成会话为 `/workspace/example-N`；家目录写作 `~`，系统临时目录写作 `<临时目录>`；会话标题、消息正文、思考、工具输出与文件内容写作 `<占位：…>`，图片数据写作 `<占位：base64 数据>`；服务端请求 ID 换成全零 UUID；`_kiro/*` 通知只保留顶层键与取值类型（`_kiro/sessions/changed` 保留结构）；配置状态与命令目录只保留结构与简单取值。消息 ID、turnId、executionId 与工具调用 ID 是随机值，原样保留。sanitize 子命令在写出前检查会话 ID、标题、工作目录、本机路径、用户名、主机名、邮箱、令牌、ARN、疑似 AWS 账号 ID 与授权 URL，检查不通过时不写出。

## Kiro CLI 3.8.0 复核（2026-12-01）

2026-12-01 10:36 本机 kiro-cli 自动升级到 3.8.0（`kiro-cli --version` 输出 `kiro-cli 3.8.0`，可执行文件的 FileVersion 也是 3.8.0）。复核在同一台 Windows x64 机器上以管理员身份、已登录状态运行 conformance/acpprobe，共两轮：

- 演练：`-no-prompt`，0 个 prompt。
- 正式探测：`-prompts approval -max-prompts 1`，1 个 prompt：会话 A 的 autopilot 设为 off 后，让 agent 在一次性项目目录执行 `echo hello > acpprobe.txt`，触发审批；审批待处理期间持有会话的进程调用一次 `_session/steer`（短文本）。

两轮各创建会话 A、B、C、D、E，共 10 个，结束时全部删除；启动的 7 个 kiro-cli 进程及其 node 子进程都在关闭 stdin 后自行退出，没有强制结束。session/list 只读，没有加载其他会话。原始帧写在仓库之外（系统临时目录下的 `prism-kiro-delivery/probe-3.8.0-20261201-1338-noprompt/` 与 `prism-kiro-delivery/probe-3.8.0-20261201-1346/`）。对照基准是 2026-11-29 三轮 3.7.0 探测的原始记录与上文各节。

旁证（已实测，文件比对）：3.8.0 的内置引擎目录（`%LOCALAPPDATA%\Kiro-Cli\kas\3.8.0-<hash>\`）与 3.7.1 的同名目录都是 1118 个文件，SHA-256 逐一相同，ACP 服务端（@kiro/agent 的 acp-server.js）没有变化；变化只在 kiro-cli.exe 本身。

### 影响设计的差异

没有。D1–D13 依据的形状与行为在 3.8.0 上逐项与 3.7.x 相同，见下文“逐项对比”。

本次另外实测到几项与版本无关、和设计假设不完全相符的行为，列在下一小节，留到下一个检查点报告。其中第 1 项已经改了插件的历史组装（提交“fix: 历史流把 steer 引导消息并入当前 Turn”，见该项的“处理”），其余各项不需要改代码。

### 留到下一个检查点的事项（新实测，与版本无关）

1. **引导消息会进入会话正文**（已实测，已处理）。`_session/steer` 仍未公布，插件按 D10 不调用它；但 Kiro 自带客户端会用它（Turn 进行中用户继续输入时），这样的会话在回放与 `_kiro/session/history` 中多出两条 `user_message_chunk`，都没有 userMessageTag：
   - 引导消息本身：`_meta.kiro.source` 为 steer，messageId 形如 `steer-<uuid>`，位于投递时的位置（本次在 pending_interaction 与 interaction_resolved 之间，也就是同一个 Turn 的中间）。
   - Turn 结束后写入的边界标记：source 同样为 steer，messageId 形如 `steering_boundary_<uuid>`，文本为空，`_meta.kiro.steeringClearedIds` 列出已清除的引导消息。

   设计（R17.3、D8）原先假设每个 Turn 只有一条用户消息。修复之前，插件的历史分段（internal/adapter/history.go 的 historySegments）遇到 messageId 不同的用户消息就开始新的 Turn，这样的一个 Turn 显示成三段：用户消息与等待中的工具调用、以引导消息为“用户消息”的回复、一段空白。夹具：`kiro-3.8.0/session_load_replay_limit.json`、`kiro-3.8.0/kiro_session_history_with_turns.json`。

   处理（提交“fix: 历史流把 steer 引导消息并入当前 Turn”，需求 17.12）：
   - internal/kiro/types.go 的 `_meta.kiro` 结构增加 source 与 steeringClearedIds，插件据此识别引导消息与边界标记。
   - 引导消息并入它之前的 Turn，不开始新 Turn，也不改变 TurnID 与 OrderKey。它显示为助手消息 Progress 中 Kind 为 status 的步骤：标题为“用户追加：”加折叠成一行的文本，整个标题至多 200 个字符；Detail 为全文，与工具输出一样先截到 4000 个字符，再受整个 turn 事件的 2 MiB 预算约束；状态为 completed。它与工具步骤按出现顺序排列。没有文本的引导消息不成为步骤。
   - 边界标记被跳过，不影响 Turn 的划分、内容与时间。
   - 回放或历史的窗口从引导消息开始时，开头一段属于窗口之前的 Turn，不计入所需的 Turn 数，读取继续向前翻页。实测窗口只对齐到普通用户消息，这种情况由 Fake 的 WindowEdge 模拟。
   - Fake 新增 steer 步骤：预置的历史 Turn 按脚本在相应位置产生引导消息，已结束的 Turn 在 turn_end 之后另有边界标记，形状取自 3.8.0 夹具；prompt 脚本不能使用 steer 步骤。
   - 选择 status 步骤的理由：SDK 的 HistoryProgressStep.Kind 有 status；Hub 规定运行中的 Turn 固定为 [user text, progress]，中间内容不能作为独立的正文消息；Codex 插件也用 status 步骤显示运行提示。
   - 补测结论：在 Panel 上，真实 steer 会话里没有显示该步骤，被拒绝的工具步骤也没有显示，也没有可展开的控件（见 README 的已知限制第 20 条）。插件输出已用真实会话核对，正确：1 个 Turn，助手消息 Progress 中有 kind 为 status、标题为“用户追加：……”的步骤，以及状态为 failed 的工具步骤。Hub 参考源码对步骤原样转发。Panel 为什么不显示没有查明。文档规定的形状是 [用户消息, type 为 progress 的消息, 最终回复]，Kiro 与 OpenCode、Claude Code 的插件把 Progress 挂在 type 为 text 的助手消息上，这只是一个可能的原因，没有实验验证。
   - 插件仍不调用 `_session/steer`（D10）。插件发起的 Turn 期间会话由插件持有，实时历史流不受影响。
2. **不持有会话的进程可以切换配置项**（已实测）。会话 A 被 p1 持有（空闲）时，p3 加载后调用 session/set_config_option，把 autopilot 从 off 改为 on，成功（两轮分别 9 与 14 毫秒），响应与随后的 config_option_update 与持有方调用时相同；新值写入会话，p1 关闭后重新加载仍为 on；p1 没有收到 config_option_update 或 `_kiro/sessions/changed`。设计中“切换若返回 SessionHeldElsewhereError（未实测）”的分支因此不会由 set_config_option 触发，保留为防御代码即可。可能的影响：Prism 对正在其他 Kiro 客户端打开的会话切换模型、推理强度或权限时，那个客户端内存中的设置不会随之更新（Kiro IDE 是否用同一套占用机制仍未测）。非持有方调用 session/set_mode 没有测试。夹具：`kiro-3.8.0/session_lease_probe.json`。
3. **进程内第一次 session/new 可能还没有模型目录**（已实测一次）。正式探测中，kiro-cli 启动约 4 秒后的第一次 session/new，响应的 configOptions 没有 model，因此也没有 effortLevel；约 0.8 秒后的 config_option_update 才带上含 model 的完整列表。演练与 3.7.0 的各轮中，第一次 session/new 的响应都已有 model。推测模型目录在进程启动后从服务端异步获取。插件的 Option_Catalog 随 config_option_update 刷新（R13.4），不受影响；可能受影响的是 kiro-cli 刚启动后立即开始的草稿：D11 按 session/new 之后当时的目录应用推理强度，目录还没有 effortLevel 时只记警告、不应用；目录到达之前 `_meta.kiro.modelId` 是否生效没有测试。夹具：`kiro-3.8.0/session_new.json` 的 p1.session_new。
4. **session/new 接受 `_meta.kiro.effortLevel`**（已实测）。以 `{"modelId":"claude-opus-5.5","effortLevel":"low"}` 新建的会话 E，effortLevel 的 currentValue 为 low（该模型默认 medium），会话清单 `_meta` 中多出 effortLevel，`_meta._meta.kiro` 回显请求。D11 中“`_meta.kiro.effortLevel` 未经测试”现在有了实测结果；D11 先 session/new、再用 session/set_config_option 应用推理强度的做法仍然成立，不需要改。夹具：`kiro-3.8.0/session_new.json` 的 p1.session_new_with_effort。
5. **完整回放时也有 replayWindow**（已实测）。带 replayLimit 加载一个没有更早内容的会话（演练中的会话 A）时，响应的 `_meta.replayWindow` 为 `{"hasMore":false,"remainingOlder":0}`，没有 oldestLoadedMessageId；上文写的是“有更早的行时另有 replayWindow”。插件把 hasMore 为 false 视为已读完（internal/adapter/body.go），不需要改；Fake 在这种情况下省略 replayWindow，插件同样接受。
6. **对 3.7.x 记录的补充**（已实测，3.7.0 原始记录）。22 个模型的目录、其中 13 个模型的 hasEffort 为 true，以及 claude-opus-5.5 的 effortLevel，在 2026-11-29 的 3.7.0 探测中就已出现：当天 19:33 的演练与 19:47 的第一轮是 8 个模型、hasEffort 都为 false，21:12 起的演练与两轮正式探测都是 22 个模型。现有夹具 session_new.json（kiroVersion 3.7.0）本身就是 22 个模型。上文 session/new 一节与 D3、D11 中“3.7.0 没有 effortLevel，3.7.1 起按模型出现”的说法，应理解为模型目录由服务端下发、随时间与账号变化，与 CLI 版本无关。设计按每次收到的完整 configOptions 处理，不受影响。

### 逐项对比

- **传输与进程**：与 3.7.x 相同（已实测）。stderr 只有两行提权警告；stdout 每行一个 JSON-RPC 对象，没有无法解析的行；initialize 在 0.95 到 1.37 秒内返回，仍在 D12 的 5 秒冷启动等待之内；每个 kiro-cli 进程有一个 node.exe 子进程；关闭 stdin 后 35 到 58 毫秒退出。入站请求只有 session/request_permission。
- **initialize**：与 3.7.x 相同（已实测）。结果只有 protocolVersion、agentCapabilities 与 authMethods，没有 agentInfo；loadSession 为 true；promptCapabilities 为 image 与 embeddedContext；sessionCapabilities 为 list、delete、close 与 fork；authMethods 同为 aws-builder-id 与 aws-iam-identity-center；`_meta.kiro` 的键与取值相同。Extension_Method_List 与 3.7.0 逐项相同（55 个，顺序也相同）：不含 `_session/steer` 与 `_session/steer/clear`，没有释放占用的扩展方法，`_kiro/session/history`、`_kiro/session/rename` 与 `_kiro/session/delete` 的名称不变。D10、需求 16.6 与 16.10 不受影响。
- **-32000 错误**：会话占用冲突的形状与 3.7.x 相同（已实测，触发于 `_session/steer/clear`）：code 为 -32000，data 为 `{"errorType":"SessionHeldElsewhereError","retryErrorType":"CLIENT_ERROR"}`，message 与 3.7.0 中被拒的 prompt 是同一模板，括号中的 pid 是持有方内置引擎进程的 pid（与该进程日志目录名中的 pid 相同），不是 kiro-cli 的 pid。session/prompt 的冲突没有重测（本次只有 1 个 prompt）；按引擎代码，两者的错误由同一个构造函数生成（推测（源码））。额度用尽与认证错误没有触发（推测，同 3.7.x）。D1、D6 不受影响。
- **session/list**：与 3.7.x 相同（已实测）。params 为 `{}`；结果只有 sessions 一个键，一页，没有 nextCursor；探针会话的条目与 3.7.0 逐键相同；source 只有 local，agentMode 有 vibe、spec、quick-spec。会话 A 的状态在 p1 中依次为 idle、in_progress、waiting_on_user、in_progress、idle（取自 `_kiro/sessions/changed` 与 focus_update）；审批待处理时 p1 的 session/list 为 waiting_on_user，同一时刻 p2 的为 idle，仍只反映本进程。条目中没有占用信息。其他客户端创建的会话另有 `_meta.kiro.nonInteractive`、`settings.codeReview.enabled`、`settings.memory.mode`、`settings.memory.reflection` 与 `settings.universalBackgroundTool.enabled` 等可选字段，插件忽略。D5、需求 8.11 不受影响。
- **_kiro/configuration/getState**：与 3.7.x 相同（已实测）。connection 视图 30 个设置项、session 视图 33 个，krn 与 3.7.0 正式探测逐项相同；仍不含模型、模式或推理强度目录。
- **session/new**：与 3.7.x 相同（已实测），另见上一小节第 3、4 项。modes 与 mode 配置项同为 vibe（显示名 Default）、spec、quick-spec、bug-fix、plan、autonomous 与 semantic_reviewer；configOptions 的顺序为 mode、model、effortLevel（当前模型支持时）、memoryReflection、autopilot、sessionToolsMessaging、contentCollection；model 默认 auto，共 22 个，其中 13 个的 `_meta.kiro.hasEffort` 为 true，并带 effortLevels、defaultEffortLevel 与 effortSchemaPath（output_config）；claude-opus-5.5 的 effortLevel 配置项 category 为 thought_level，取值 low、medium、high、xhigh（显示名 xHigh）、max，默认 medium；auto 没有 effortLevel。autopilot 为 on 或 off，默认 on，把会话 A 改为 off 不影响随后新建的会话。`_meta.kiro` 的 modeId 与 modelId 被接受。30 到 91 毫秒返回。D4、D7、D11 不受影响。
- **session/set_config_option**：与 3.7.x 相同（已实测），另见第 2 项。响应为完整的 configOptions，随后一条 config_option_update，6 到 14 毫秒；会话 B 从 claude-opus-5.5 切到 auto 后，effortLevel 从列表中消失。
- **session/set_mode**：与 3.7.x 相同（已实测）。响应为 `{}`，随后 available_commands_update、config_option_update（mode 的 currentValue 变为新模式）、session_info_update（context_usage）与 `_kiro/policy/changed`、`_kiro/tools/didChange`、`_kiro/steering/documents_changed`；没有 current_mode_update；模式写入会话，重新加载后与 session/list 中都是 quick-spec。
- **session/prompt 与流式更新**：与 3.7.x 相同（已实测）。请求的内容字段为 prompt；成功响应只有 `{"stopReason":"end_turn"}`，Turn 耗时 16.4 秒（其中约 11.3 秒是探针故意推迟回复审批）。时间点（相对写出 prompt）：config_option_update 7 毫秒、user_message_id_assigned 24 毫秒、turn_start 66 毫秒、tool_call 2088 毫秒、审批请求与 pending_interaction 2208 毫秒；回复审批后约 9 毫秒收到 interaction_resolved；tool_call_update 依次为 in_progress（两次）与 completed；turn_end 比响应早 12 毫秒。没有回显 user_message_chunk。这次回复没有 agent_thought_chunk（是否思考取决于模型，3.7.0 的 cancel 场景有 206 个）。回复片段的统计见下文。
- **session/request_permission**：与 3.7.x 相同（已实测）。toolCall 的 title 是命令文本；options 为 accept（allow_once）、always-accept（allow_always）、reject（reject_once）与 always-reject（reject_always）；`_meta.kiro` 有 toolId、command、consent、consentRound、askId、askKind（tool_call_approval）与 requester；consent 有 capability、resource、askType（implicit）、triggeringResource、workspaceRoot 与 scopes（session、workspace、user），仍没有 persistableConsent。一次性允许的回复被接受。D9 不受影响。
- **session_info_update 的 kind**：与 3.7.x 相同（已实测），另外实测到上文推测的 steering_queued、steering_injected 与 steering_cleared：steering_queued 在 steer 的响应之前到达，`_meta.kiro` 有 messageId 与 content（引导消息原文）；steering_injected 在工具结果之后、回复之前到达，字段相同；steering_cleared 在 turn_end 之后、响应之前到达，`_meta.kiro.messageIds` 列出清除的引导消息。插件把它们当作其他 kind 忽略，它们也不算 Prompt_Acknowledgement。
- **_session/steer**：仍未公布（已实测），D10 不变。引擎实际会处理它（已实测）：请求为 `{"sessionId","message"}`，持有会话的进程在审批待处理时调用，6 毫秒返回 `{"queued":true,"messageId":"steer-<uuid>"}`，引导消息在工具结果之后注入同一个 Turn，agent 的回复回应了它；不持有会话的进程调用时以 SessionHeldElsewhereError 被拒（与 `_session/steer/clear` 相同）。与 inferred.json 和 Fake 的推测相比多了 messageId；按引擎代码，没有进行中的 Turn 时同样返回 queued 为 true，消息留到下一个 Turn，而 Fake 返回 queued 为 false（推测（源码））。插件只读 queued，形状兼容。引导消息会持久化为用户消息，见上一小节第 1 项。夹具：`kiro-3.8.0/session_steer.json`、`kiro-3.8.0/session_prompt_end_turn.json`。
- **_kiro/session/history**：与 3.7.x 相同（已实测）。不带游标时返回空；以 turn_end 的 messageId 为游标、limit 为 2 时返回 11 条，hasMore 为 true，oldestLoadedMessageId 为用户消息，以它为游标的下一页 0 条，窗口仍对齐到消息边界；元素不带 replay 标记；在没有加载该会话的全新进程中第一次调用 114 到 128 毫秒。D8 不受影响，另见第 1 项。
- **session/load 与回放**：与 3.7.x 相同（已实测），另见第 5 项。9 到 120 毫秒返回，不回显 sessionId；回放的每条更新带 `_meta.kiro.replay: true`，同时推送的状态更新（响应之前的 config_option_update 与 focus_update，响应之后的 context_usage 与 available_commands_update）不带标记。replayLimit 为 4 时 replayWindow 为 `{"hasMore":true,"remainingOlder":1,"oldestLoadedMessageId":"<用户消息 ID>"}`，以该 ID 为游标的 history 返回 0 条。另一个进程的 Turn 进行中时加载，回放末尾仍是合成收尾：status 为 failed、messageId 以 `-result-synthetic` 结尾的 tool_call_update，以及 boundarySource 为 recovered、stopReason 为 cancelled、messageId 以 `-turn-end-synthetic` 结尾的 turn_end；加载后 5 秒内没有收到该 Turn 的更新或审批。
- **会话占用与 session/close**：与 3.7.x 相同（已实测）。加载被占用的会话总是成功（Turn 进行中 16 毫秒，空闲时 93 到 120 毫秒）；第二个进程没有接管会话：Turn 进行中与空闲时，它调用需要写入租约的 `_session/steer/clear` 都以 SessionHeldElsewhereError 被拒（7 到 11 毫秒）；p1 对会话 session/close 之后，p3 重新加载再调用同一方法成功（`{"cleared":true,"messageIds":[]}`），说明 session/close 释放占用。释放占用的方法仍只有标准的 session/close。D1、D2 不受影响。
- **_kiro/session/rename**：与 3.7.x 相同（已实测）。响应 `{"success":true}`，5 到 8 毫秒；会话已加载时随后有 `_kiro/sessions/changed` 与 focus_update；在没有加载该会话的全新进程中同样成功，这次没有通知（3.7.0 正式探测 2 也是如此）。
- **session/delete 与 _kiro/session/delete**：与 3.7.x 相同（已实测）。标准方法返回 `{}`，扩展方法返回 `{"success":true}`；已加载与未加载的会话都能删除，16 到 39 毫秒，随后推送 `_kiro/sessions/changed`。
- **其他通知**：与 3.7.x 相同（已实测），仍是“其他通知”表中的 10 个 `_kiro/*` 方法，插件全部忽略。
- **V2 agent 配置自动升级**：与 3.7.x 相同（已实测）。`kiro-cli settings chat.enableAutoAgentUpgrade` 仍输出 “No value associated with chat.enableAutoAgentUpgrade”（退出码 1），即未设置；探针没有修改该设置；所有 `acp --agent-engine=v3` 启动的 stderr 都没有与升级相关的输出。

### 回复片段的数量与时间跨度（供进度事件合并参考）

时间相对写出 prompt；间隔是相邻两个片段到达时间之差，相隔超过 1 秒算新的一段输出。

| 记录 | 片段 | 首个 | 末个 | 跨度 | 相邻间隔 | 说明 |
| --- | --- | --- | --- | --- | --- | --- |
| 3.8.0 approval 的回复 | 32 个 agent_message_chunk，148 个字符 | 15425 ms | 16345 ms | 920 ms | 中位数 0 ms，p90 116 ms，最大 296 ms；一段 | 回复同时回应了引导消息，比一句话的回复长；没有思考片段 |
| 3.7.0 approval 的回复 | 6 个 | 13623 ms | 13625 ms | 2 ms | 最大 1 ms；一段 | 一句话 |
| 3.7.0 cancel 的回复 | 179 个 | 18788 ms | 22860 ms | 4072 ms | p90 1 ms，最大 358 ms；一段 | 收到首个片段后中断 |
| 3.7.0 cancel 的思考 | 206 个 agent_thought_chunk | 3255 ms | 18774 ms | 15519 ms | p90 252 ms，最大 3194 ms；四段 | 插件不展示思考 |
| 3.7.0 image、reply 的回复 | 各 1 个 | 约 1920 ms | — | 0 | — | 短回复 |

3.7.0 的数字取自当时的原始帧，按同一方法重新统计。

### 本次复核对探针的改动

- `-max-prompts`：本次授权的 prompt 上限（1 到 3，默认 3），超出的场景被跳过；这次为 1。
- 审批待处理时，持有会话的进程调用一次 `_session/steer`（未公布也调用，记录中 advertised 为 false）。
- 用需要写入租约的 `_session/steer/clear` 判断占用归属，不发 prompt 就能看到 SessionHeldElsewhereError：第二个进程在 Turn 进行中与空闲时各调用一次，持有方 session/close 之后再调用一次；空闲时第二个进程另切换一次会话 A 的 autopilot。
- 会话 B 优先选公布了推理强度的模型；B 有 effortLevel 时，以同一模型与另一个推理强度新建会话 E 测试 `_meta.kiro.effortLevel`，随后删除 E。
- Turn 的记录增加各类更新最后一次到达的时间与片段统计（数量、首末时间、相邻间隔的分位数与连续输出段）。
- 脱敏：引导消息原文写作 `<占位：引导消息>`（包括 steering_* 的 `_meta.kiro.content`）；空文本原样保留为空串。

重新运行：

```
go run ./conformance/acpprobe -prompts approval -max-prompts 1   # 1 个 prompt：审批、steer 与占用探测
go run ./conformance/acpprobe -no-prompt                         # 不消耗额度的演练，同样包含占用探测与会话 E
```

### 3.8.0 夹具

形状与现有夹具不同的部分写在 `conformance/fakeacp/testdata/kiro-3.8.0/`，kiroVersion 为 3.8.0，来自正式探测；上文列出的 3.7.0 夹具保持不变。这些文件由 sanitize 子命令的脱敏输出挑选而成（只选取交互记录，不改取值），写入前后都通过了 sanitize 的隐私检查。

| 夹具 | 内容 |
| --- | --- |
| session_steer | 审批待处理时的 `_session/steer` 与 steering_queued |
| session_prompt_end_turn | 带审批与引导消息的完整 Turn：steering_queued、steering_injected、steering_cleared 与 32 个回复片段 |
| session_lease_probe | 第二个进程调用 `_session/steer/clear`：Turn 进行中与空闲时被拒，持有方 session/close 之后成功；空闲时非持有方的 session/set_config_option |
| session_new | 会话 A：进程内第一次 session/new，响应没有 model，模型目录随后经 config_option_update 到达；会话 E：`_meta.kiro` 带 effortLevel |
| session_load_replay_limit | 全新进程以 replayLimit 加载：回放中的引导消息与边界标记，以及 replayWindow |
| kiro_session_history_with_turns | 带游标的历史：页中的引导消息 |
