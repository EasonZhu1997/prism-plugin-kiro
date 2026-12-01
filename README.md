# prism-plugin-kiro

乐奇棱镜（Rokid Prism）的 Kiro 插件。插件通过 Kiro CLI 的原生 ACP（`kiro-cli acp --agent-engine=v3`）把本机的 Kiro 会话接入 Prism Hub，你可以在 Prism Panel 和 Rokid 眼镜上浏览、继续、新建并控制这些会话。

- **插件 ID**：`kiro`，当前版本 0.1.0
- **集成模式**：`protocol-native`，经 Kiro CLI 的 ACP 协议工作，不操作 Kiro IDE 窗口
- **插件协议**：PluginBridge v4，Hub 以子进程启动插件，经 stdio 通信
- **Kiro CLI**：V3 引擎，已在 3.7.1 与 3.8.0 上验证。ACP 契约在 3.7.0 上实测，在 3.8.0 上复核（没有影响设计的差异）；真实环境冒烟测试与 Panel 端到端检查使用 3.7.1
- **Prism Hub**：0.1.24 或更高

## 功能

- **会话列表**：列出 Kiro 会话记录中所有工作目录下的本机会话，带标题、工作目录、最近活动时间与模式。列出、选择、挂载与订阅会话都不会打开会话。
- **继续会话**：向已有会话发送文本与图片。Kiro 受理消息后插件立即返回回执，不等任务结束。
- **新建会话**：支持 Panel 的草稿流程，发送首条消息前可以选择模型、推理强度、计划模式与权限（草稿中推理强度的条件见“使用说明”）；也支持直接用首条消息新建。工作目录必须是本机已存在的绝对路径。
- **流式进度**：实时推送回复文本、工具调用（标题、种类与步骤状态）和运行状态。回复文本按会话合并推送，同一会话每 200 毫秒至多推送一次最新的回复；工具调用与审批逐条推送。Kiro 的思考内容不进入回复、摘要与历史。
- **历史流**：按从新到旧推送最近的 Turn（一次提问及其回复，最多 20 个），工具调用显示为步骤；Prism 发起的任务进行中，正文实时更新。Hub 读取插件输出的单行上限为 2 MiB，单个 Turn 过长时，正文与工具输出会被截断并标注“内容过长，已截断”。
- **反向同步**：对 Prism 订阅的会话轮询会话列表，标题、更新时间或状态变化后 30 秒内更新 Hub 的会话目录与会话详情，会话被删除时推送删除。轮询不打开会话，这些更新也不会作为消息出现在对话中。
- **等待任务**：任务结束后返回最终结果，完成时的摘要为最终回复的前 600 个字符。单次等待最长 15 分钟，到期不会取消 Kiro 中的任务。
- **中断**：先以“取消”回复待处理的审批，再通知 Kiro 取消任务，2 秒内返回。被中断的请求仍留在会话上下文中，见已知限制第 14 条。
- **工具审批**：会话权限为 Supervised 时，Kiro 执行工具前的权限请求会以审批卡片推送到 Panel 与眼镜，动作直接使用 Kiro 提供的选项（实测为 Allow、Always allow、Deny、Always deny）。任务结束或被中断时，仍未处理的审批以“取消”收尾。
- **模型与推理强度切换**：选项来自 Kiro 为该会话公布的配置。Kiro 按模型公布推理强度，只有会话当前模型有该选项时才出现推理强度控件。
- **Vibe/Spec**：在 Panel 上以计划模式开关呈现，见下文“使用说明”。
- **权限切换**：自动执行（Autopilot）与修改前请求审批（Supervised）。
- **重命名与删除**：名称去除首尾空白后不能为空；Prism 发起的任务进行中不能删除该会话（返回 session_busy）。不支持置顶与归档。Prism Panel 目前没有这两项的入口，见已知限制第 17 条。
- **图片附件**：支持 PNG、JPEG、GIF 与 WebP，单个不超过 20 MiB，可以只发图片。任一附件不合格时，整条消息在发给 Kiro 之前就被拒绝，错误中写明附件名与原因。
- **统一诊断**：按 Hub 0.1.24 的统一诊断协议上报 Kiro CLI 的状态与版本（版本取自 `kiro-cli --version`）。
- **隐私**：插件日志以及返回给 Hub 的错误与诊断中，用户主目录写作 `~`，不含访问令牌、OAuth 授权 URL 与图片数据；日志不记录消息正文。

v0.1.0 不包含：Kiro IDE 窗口的实时同步与任何 IDE 自动化、Kiro CLI 的 V1 与 V2 引擎、来源为 remote 的会话、账户用量、上下文压缩、goal 与 workflow、MCP 管理、托管终端，以及运行过程视图（readStatus）。

### 使用说明

- **工具审批需要先切到 Supervised**：Kiro 新会话默认是“自动执行（Autopilot）”，工具调用不经确认直接执行，Prism 收不到审批。需要在 Panel 或眼镜上审批工具调用时，先在会话详情中把权限切换为“修改前请求审批（Supervised）”；新建会话时也可以在草稿中选好，插件会在发送首条消息之前应用。切换只作用于当前会话，新会话仍默认为 Autopilot。
- **推理强度**：Kiro 按模型公布推理强度选项（`effortLevel`）。会话详情只在当前模型有该选项时显示推理强度控件，切换模型后控件随之出现或消失。Kiro CLI 3.7.1 实测：claude-opus-5.5 有 low、medium、high、xhigh、max 五档，auto 没有。
- **Vibe/Spec（计划模式开关）**：Hub 0.1.24 没有通用的模式控件，插件把 Kiro 的模式映射为 Panel 上的计划模式开关。当前模式为 `spec` 或 `quick-spec` 时开关为开；为 `vibe` 或其他模式（`plan`、`bug-fix`、`autonomous` 以及 agent 提供的模式）时显示为关。打开开关切到 `quick-spec`（会话没有 `quick-spec` 时用 `spec`），关闭开关切到 `vibe`。会话既没有 `spec` 也没有 `quick-spec` 时不显示开关；没有 `vibe` 时，开关打开后不能在 Panel 上关闭。
- **草稿中的选项**：草稿的模型、推理强度、权限与计划模式选项，来自插件最近一次从 Kiro 得到的会话目录（打开会话或会话的选项变化时更新，下称“最近目录”）。插件启动后还没有打开过任何会话时，草稿不显示这些选项，新会话使用 Kiro 的默认设置；可以先在 Prism 中查看任一已有会话的历史，再新建会话。草稿中没有选择的项不传给 Kiro，保持 Kiro 的默认值。
- **草稿中的推理强度**：Kiro 只公布当前模型的推理强度选项，插件无法提前知道其他模型有哪些档位，所以草稿按以下规则处理：
  - 草稿的模型是你在草稿中选择的模型；没有选择时，取最近目录的当前模型。
  - 只有草稿的模型就是最近目录的当前模型，并且最近目录有推理强度选项时，草稿才显示推理强度。
  - 在草稿中换成另一个模型时，已选的推理强度被清除；新模型不是最近目录的当前模型时，推理强度控件也不再显示。
  - 插件在新会话创建之后、发送首条消息之前应用所选的推理强度。新会话不支持该取值或应用失败时，插件不应用它，只记录一条中文警告，首条消息照常发送，推理强度保持 Kiro 的默认设置。
- **其他 Kiro 客户端在任务中追加的消息**：在其他 Kiro 客户端中，任务进行时追加的消息会并入当前这一轮。插件把它并入当前这一轮，输出为回复进度中的“用户追加：……”步骤，与工具调用按出现顺序排列，不单独成为一轮对话。Panel 目前不显示这个步骤，见已知限制第 20 条；回复正文里仍能看到模型对追加内容的回应。

## 架构

```text
Prism Panel / Rokid 眼镜
        │  经 Prism Cloud
        ▼
Prism Hub（0.1.24 或更高）
        │  PluginBridge v4：stdio，每行一个 JSON，字段为 snake_case
        ▼
prism-plugin-kiro（本插件，Hub 以子进程启动）
        │  ACP：stdio，换行分隔的 JSON-RPC 2.0
        ▼
kiro-cli acp --agent-engine=v3（插件启动并独占的后台进程，只有一个，所有会话共用）
        │
        ▼
~/.kiro（Kiro 的会话数据与会话占用记录，只由 kiro-cli 读写）
```

- Panel 与眼镜经 Prism Cloud 访问 Hub，不直接连接插件。Hub 以子进程启动插件并设置 `PRISM_PLUGIN_PROTOCOL_VERSION=4`，该变量存在且不是 4 时插件输出中文错误并退出。插件的 stdout 只写 PluginBridge 消息，中文运行日志写 stderr。
- 插件在需要时自行启动 `kiro-cli acp --agent-engine=v3` 并独占它的 stdin 与 stdout，启动参数固定。插件不调用认证方法，使用 Kiro CLI 已保存的登录状态；只通过 ACP 读写 Kiro 会话，不直接读写 `~/.kiro`。
- **会话占用**：Kiro 把会话的占用记在最先打开它的 kiro-cli 进程名下，直到该进程关闭会话或退出；其他进程仍能读取和重命名该会话，但不能在其中发消息。因此插件空闲时不占用任何会话：只在 Prism 发起的任务、历史读取和需要打开会话的切换动作期间打开会话，用完立即关闭，下次发送时再重新打开（实测通常 10 到 120 毫秒；新启动的 kiro-cli 第一次打开会话曾用约 1.35 秒）。
- 插件并发处理 Hub 的请求，等待任务结束期间仍能中断任务和处理审批。
- kiro-cli 意外退出时，进行中的任务以失败结束，插件不重发未完成的消息。之后有请求需要 Kiro 时插件重新启动它，连续失败的间隔从 1 秒起倍增、最长 30 秒；连续 5 次失败后暂停自动重启，直到 Hub 下一次探测。插件退出（包括被强制结束）后，kiro-cli 也会在 10 秒内退出。
- Hub 在开启远程访问时与每次操作前都会探测插件。kiro-cli 首次启动或重启正在进行时，探测最多等待 5 秒，等 Kiro CLI 就绪再返回；其他情况下立即返回。这样首次开启远程访问与 Hub 重启后的第一条消息不会因为“正在启动 Kiro CLI”而失败。
- 只刷新会话目录或会话详情的事件（例如轮询发现的变化，以及切换与重命名之后的刷新）以 `session.info` 推送：Hub 0.1.24 照常用它更新目录与详情，但不会把它显示在对话中（见 [docs/CONTRACT.md](docs/CONTRACT.md) 的 D13）。
- 会话详情不填写 conversation_id，由 Hub 填入 Prism 会话 ID，并以它缓存详情。Hub 缓存了某个会话的详情之后，不再向插件读取，只把事件与切换结果中的详情与缓存合并，插件省略的键沿用旧值。因此插件每次都给出审批与运行状态的全部字段，并显式清空 Kiro 没有公布的控件（见 D14）。
- 回复文本的进度事件按会话合并：静默之后的第一条立即推送，之后同一会话每 200 毫秒至多推送一条；同一会话的其他事件推送之前，先推出待推送的那条，事件顺序不变。Hub 0.1.24 用每个事件的文本整段替换 Panel 上同一条回复，合并只少了中间状态（见 D15）。
- Kiro CLI 的 ACP 实测形状（3.7.0 探测，3.7.1 冒烟测试补充，3.8.0 复核）与设计决定见 [docs/CONTRACT.md](docs/CONTRACT.md)。

## 前置条件

使用插件：

- Prism Hub 0.1.24 或更高（Manifest 的 `min_hub_version`），统一诊断依赖 Hub 0.1.24 的诊断协议。
- 已安装并登录 Kiro CLI。安装方法见 [Kiro 官方安装文档](https://kiro.dev/docs/getting-started/installation/)，安装后在终端运行 `kiro-cli login` 完成登录；插件不会代为登录。插件已在 3.7.1 与 3.8.0 上验证（各自的验证内容见开头的说明）；可用 `kiro-cli --version` 查看版本，用 `kiro-cli update` 升级。
- 从源码本地安装时，本机还需要 Go，并且 Hub 进程的 `PATH` 中能找到 `go`：Hub 安装时会执行 `go build`。

开发与验证：

- Go 1.25 或更高（`go.mod` 声明 `go 1.25`）。
- Node.js 22 或更高（`package.json` 的 `engines`，CI 使用 Node.js 26），用于发布脚本。
- Python 3.10 或更高，只用于真实环境冒烟测试，不需要第三方包。
- 冒烟测试还需要已登录的 Kiro CLI，并会消耗 Kiro 账户额度。

## 安装

### 从源码本地安装

Hub 安装时把所填目录整个复制到它的插件目录（默认为 `~/.prism/pluginbridge-plugins/kiro/versions/<版本>`），不排除任何文件，直接填写仓库目录会连 `.git` 一起复制。建议按下面的步骤从干净的导出安装，或使用发布包（见下一节）。

1. 用 `git archive` 把已提交的源码导出到仓库之外的目录（`<导出目录>` 需已存在）：

   ```bash
   git archive --format=tar --prefix=prism-plugin-kiro/ -o <导出目录>/prism-plugin-kiro.tar HEAD
   tar -xf <导出目录>/prism-plugin-kiro.tar -C <导出目录>
   ```

2. 在 Hub 的 Agents 区域点击“管理插件”，在安装地址输入框中填写 `<导出目录>/prism-plugin-kiro` 的本地路径（该输入框也接受 Git URL 与 .zip、.tar.gz 下载地址），然后点击“安装”。
3. Hub 复制源码后，在复制出的目录中执行 `go build` 生成插件可执行文件（目录同时含 `go.mod` 与 `cmd/kiro-adapter/main.go`）。所以 Hub 进程的 `PATH` 中必须有 `go`，安装 Go 之后要重启 Hub 才能找到它；Hub 还需要能下载 Go 依赖，无法访问默认的 Go 模块代理时，见“构建与单元测试”中的代理设置。构建失败时 Hub 只显示 `build go plugin binary` 与退出状态，不显示 `go build` 的输出，可以在导出的目录中运行 `go build ./cmd/kiro-adapter` 查看原因。
4. 修改源码后，先提交，再重新导出并安装。安装同一版本时，Hub 会先删除该版本原有的目录，再复制和构建，不需要先卸载。不过在 Windows 上，插件进程运行期间它的可执行文件被锁住，这时重装会失败。开启远程访问后插件进程会一直运行，关闭远程访问也不会让它退出。这种情况下要先在 Kiro 的 Agent 卡片菜单中选择“卸载 Agent 插件”，再安装新的导出；Hub 卸载时会先结束插件进程，再删除文件。卸载同时会关闭 Kiro 的远程访问，并删除配置文件中 `bridge.plugins.kiro` 的设置（包括下文的 `env`），安装后要重新开启远程访问，需要时补回 `env`。

### 从 Prism Plugin Registry 安装

发布的版本通过 Prism 审核后，Kiro 会出现在 Hub 与 Panel 的插件目录中，可以在“管理插件”中直接安装。Registry 分发的平台包已含编译好的可执行文件，不需要 Go。

### 开启远程访问

要在 [Prism Panel](https://prism-panel.rokid.com) 与 Rokid 眼镜上使用 Kiro，需要在 Hub 中为 Kiro 开启远程访问：在 Kiro 的 Agent 卡片上选择“开启远程”，卡片显示“已开启远程”即可。开启远程访问会在 Prism Cloud 注册该插件；Hub 提示此账号的远程插件已达上限时，先关闭另一个插件的远程访问。

- 安装后、开启远程访问之前，Hub 不会启动插件，也看不到 Kiro 会话：Hub 的插件目录、会话索引与反向同步只包含已开启远程访问的插件，插件进程在 Hub 第一次调用它时才启动。
- 开启远程访问时，Hub 探测一次插件，插件不可用时开启失败。插件首次启动时会等待 Kiro CLI 就绪（最多 5 秒）再回答探测；如果仍提示正在启动 Kiro CLI，等几秒再开一次。
- Agent 卡片上的“Runtime 可用”不代表 Kiro CLI 已就绪，见已知限制第 12 条。

## 配置（PRISM_KIRO_CLI）

插件按以下顺序查找 kiro-cli：

1. 环境变量 `PRISM_KIRO_CLI`。设置后只使用它指定的文件，值必须是 kiro-cli 可执行文件的绝对路径。文件不存在、是目录或（macOS 与 Linux 上）没有执行权限时，插件报告位置无效，不会再查找其他位置。
2. `PATH` 中的 `kiro-cli`（Windows 上按 `PATHEXT` 补扩展名）。
3. 平台默认安装位置：Windows 为 `%LOCALAPPDATA%\Kiro-Cli\kiro-cli.exe`，macOS 与 Linux 为 `~/.local/bin/kiro-cli`。

找到 kiro-cli 之前，插件在 Hub 每次探测时都会重新查找，所以把 Kiro CLI 装到默认位置后不需要重启 Hub。

Hub 只从自身环境向插件进程传递一组固定的变量（例如 `PATH`、`HOME`、`LOCALAPPDATA`），在系统或终端中设置的 `PRISM_KIRO_CLI` 不会传到插件。需要指定路径时，在 Hub 的配置文件（默认为 `~/.prism/config.yaml`）中为 kiro 插件添加 `env`：

```yaml
bridge:
  plugins:
    kiro:
      # 保留 Hub 安装插件时写入的其他字段，只添加 env
      env:
        PRISM_KIRO_CLI: '<kiro-cli 可执行文件的绝对路径>'
```

Windows 路径放在单引号中，反斜杠不需要转义。保存后 Hub 会在几秒内重新读取配置，并用新的环境变量重启插件，不需要重启 Hub。开发时直接启动插件（例如运行一致性套件或冒烟测试）不经过 Hub，环境变量会照常传给插件。

## 常见问题

Hub 0.1.24 的 Agent 卡片不展示 Kiro 的结构化诊断，Panel 只显示 Kiro 是否可用以及原因。常见原因与处理方法：

| 原因 | 处理方法 |
| --- | --- |
| 正在启动 Kiro CLI | 插件已在后台启动 kiro-cli，探测最多等待 5 秒，通常在这之前就绪。仍出现该提示时稍候重试；开启远程访问时出现该提示，等几秒再开一次 |
| 未找到 Kiro CLI | 按 Kiro 官方安装文档安装，或按上文设置 `PRISM_KIRO_CLI` |
| `PRISM_KIRO_CLI` 指向的位置无效 | 改为 kiro-cli 可执行文件的绝对路径 |
| 需要登录 | 在终端运行 `kiro-cli login`，然后在 Prism 中重试。插件收到 Hub 的探测后才在后台确认登录状态，所以登录后的第一次重试可能仍提示需要登录，稍候再试一次 |
| Kiro CLI 不兼容（缺少会话加载、列表或关闭能力，或不支持 V3 引擎） | 用 `kiro-cli update` 升级 Kiro CLI |
| Kiro CLI 启动失败或 30 秒内没有完成初始化 | 确认 `kiro-cli` 能在终端中正常运行。连续 5 次启动失败后插件暂停自动重启，Hub 下一次探测时再试 |
| 任务失败：“Kiro 账户本月用量已达上限，请升级套餐或下月再试” | 升级 Kiro 套餐或等下月额度恢复。额度用尽不影响 Kiro 在 Hub 中的可用状态 |

### 查看插件日志

插件的中文运行日志写到 stderr，已经脱敏。Hub 把插件的 stderr 转到 Hub 自己的 stderr，但 Hub 0.1.24 桌面端只在设置了 `HOME` 环境变量时，才把 Hub 的输出写入 `~/.prism/logs/desktop-sidecar.log`，而且每次启动 Hub 都会覆盖这个文件。Windows 默认没有 `HOME`，这时插件日志不会保存。排查问题时，可以用以下两种方法查看插件日志：

- **手动运行插件**：构建后在终端运行 `bin/prism-plugin-kiro`（Windows 上为 `.\bin\prism-plugin-kiro.exe`），输入下面这行并回车：

  ```json
  {"id":"1","method":"adapter.probe","params":{}}
  ```

  stdout 输出探测结果（含诊断），日志直接显示在终端。Kiro CLI 启动较慢时，第一次结果可能仍是“正在启动 Kiro CLI”，稍后再输入一次即可。关闭 stdin（Windows 上按 Ctrl+Z 后回车，macOS 与 Linux 上按 Ctrl+D）后插件退出。手动运行时插件使用终端的环境变量，与 Hub 传给插件的环境可能不同。

- **用冒烟脚本**：`python conformance/real_smoke.py --only probe --output-dir <仓库之外的目录>` 只运行探测场景，不发送 prompt。插件的 stderr 保存在输出目录的 `plugin-stderr-<序号>.log` 中，运行其他场景时也一样。

## 开发与验证

### 仓库布局

| 路径 | 说明 |
| --- | --- |
| `pluginbridge-plugin.yaml` | 插件 Manifest |
| `package.json` | 插件 ID 与版本（与 Manifest 一致），以及发布脚本要求的 Node.js 版本 |
| `cmd/kiro-adapter/` | 插件入口 |
| `internal/bridgeserver/` | 并发处理请求的 PluginBridge stdio 服务端 |
| `internal/adapter/` | PluginBridge 方法的实现 |
| `internal/kiro/` | kiro-cli 定位、进程监管、ACP 客户端与会话状态 |
| `internal/redact/` | 外发文本脱敏与中文日志 |
| `conformance/fakeacp/` | 假 Kiro ACP 代理，含可执行入口 `cmd/fake-kiro-cli` 与 `testdata/` 夹具 |
| `conformance/driver/` | 经 stdio 驱动插件的一致性检查 |
| `conformance/validate_manifest/` | Manifest 与 `plugin-release.json` 的严格校验器 |
| `conformance/runner/` | 一致性套件的统一入口 |
| `conformance/acpprobe/` | 探测真实 kiro-cli 的 ACP 形状 |
| `conformance/real_smoke.py` | 真实环境冒烟测试 |
| `scripts/` | 发布脚本：`verify-release.mjs`、`probe.mjs`、`stage-release.mjs` 与 `create-release-metadata.mjs` |
| `docs/CONTRACT.md` | Kiro CLI ACP 契约：实测形状与设计决定 |
| `.github/workflows/` | CI（`ci.yml`）与发布（`release.yml`）工作流 |
| `.agents/skills/prism-plugin-maintainer/` | 插件维护 Skill |

### 构建与单元测试

```bash
go build ./...
go vet ./...
gofmt -l .        # 应无输出
go test ./...
go build -o bin/prism-plugin-kiro ./cmd/kiro-adapter    # Windows 上改为 -o bin/prism-plugin-kiro.exe
```

Manifest 的 `command` 指向 `./bin/prism-plugin-kiro`，Windows 上 Hub 会自动补 `.exe`。单元测试以假 Kiro ACP 代理（`conformance/fakeacp`）为后端，不需要真实的 Kiro CLI 与账号。

SDK 依赖为 `github.com/Rokid-Prism/prism-plugin-sdk`，锁定伪版本 `v0.1.2-0.20261126035615-cbc423164701`（含 `Diagnostic` 类型）。模块路径以 SDK `go.mod` 的声明为准；SDK README 中写作 `github.com/prism-rokid/prism-plugin-sdk`，与 `go.mod` 不一致。全部依赖经公共 Go 模块代理解析，`go.mod` 中没有 `replace`。CI 设置 `GOPROXY=https://goproxy.cn,direct` 与 `GONOSUMDB=github.com/Rokid-Prism/*`；本机无法访问默认代理时可以同样设置：

```bash
go env -w "GOPROXY=https://goproxy.cn,direct"
go env -w "GONOSUMDB=github.com/Rokid-Prism/*"
```

`go env -w` 写入当前用户的 Go 配置，Hub 从源码安装插件时执行的 `go build` 也会使用这些设置。

### 一致性套件

```bash
go run ./conformance/runner
```

一致性套件不需要真实的 Kiro CLI 与账号。runner 依次执行四步，任一步失败都会输出中文原因并以非 0 退出码结束：

1. 用 SDK 的 `manifest.valid.json` 与 `manifest.invalid-unknown-field.json` 自检 Manifest 校验器。
2. 按 SDK 的 `manifest.schema.json` 严格校验本插件的 Manifest，没有任何豁免。
3. 把插件、`fake-kiro-cli` 与一致性驱动构建到临时目录。
4. 驱动经 stdio 启动插件（`PRISM_KIRO_CLI` 指向 `fake-kiro-cli`），依次检查 probe、discover、会话列表、草稿与新建会话、订阅、waitForRun、回复片段突发时进度事件的合并、历史流、模型、推理强度、计划模式与权限切换、重命名、工具审批、中断、删除与关闭，并确认每个 Turn 结束、每次读取与每个切换动作之后插件都关闭了会话，结束时没有打开的会话。

SDK 的 schema 与样例取自 Go 模块缓存中锁定版本的 SDK，不依赖相邻目录的 SDK checkout。`conformance/run.sh` 与 `conformance/run.ps1`（`pwsh -File conformance/run.ps1`）只调用同一条命令，参数原样透传，例如用 `-plugin <插件可执行文件>` 检查已构建的插件。

### Manifest 校验

```bash
go run ./conformance/validate_manifest -manifest pluginbridge-plugin.yaml
```

省略 `-schema` 时使用锁定版本 SDK 的 `conformance/manifest.schema.json`。CI 另外运行 SDK 的 `validate-official-manifest`。

### 发布脚本

```bash
node scripts/verify-release.mjs --platform windows-x64    # 平台为 macos-arm64、macos-x64、windows-x64 或 linux-x64，可加 --tag v0.1.0
node scripts/probe.mjs                                    # 需要先构建 bin/ 下的插件
node --test scripts/lib/release.test.mjs
```

`verify-release.mjs` 检查 Manifest 的必填字段与图标地址、Manifest 与 `package.json` 的版本是否一致、tag 是否为 `v<版本>` 以及平台是否合法。`probe.mjs` 像 Hub 一样启动插件并发送一次 `adapter.probe`，确认 `plugin_id` 为 `kiro`、stdout 只有 PluginBridge 消息，且关闭 stdin 后插件正常退出。

### 真实环境冒烟测试

`conformance/real_smoke.py` 经 stdio 驱动本地构建的插件，后端是本机已登录的 kiro-cli。脚本在系统临时目录新建一次性项目，依次验证探测、会话列表、经草稿新建会话、发送与流式进度、waitForRun、历史流、模型切换、推理强度、模式切换、权限切换、重命名、工具审批、中断、图片附件与删除，并从插件日志确认每次用完会话后插件都关闭了它。

```bash
python conformance/real_smoke.py --list       # 列出场景、依赖与每个场景的 prompt 数
python conformance/real_smoke.py --only list  # 只运行指定场景（自动带上依赖）；list 不发送 prompt
python conformance/real_smoke.py --plugin <插件可执行文件> --output-dir <仓库之外的目录>
```

- 全部运行会发送 5 个 prompt，消耗 Kiro 账户额度。prompt 都很短，脚本开头会打印本次将发送的数量。
- 只操作自己在一次性项目中创建的会话，结束时（包括失败与 Ctrl+C）删除这些会话与一次性项目目录。
- `--plugin` 默认为 `bin/prism-plugin-kiro`（Windows 上带 `.exe`）；`--kiro-cli` 经 `PRISM_KIRO_CLI` 指定 kiro-cli。协议帧（`plugin-frames-<序号>.jsonl`）与插件 stderr（`plugin-stderr-<序号>.log`）写入 `--output-dir`，该目录必须在仓库之外，默认为系统临时目录下的 `prism-kiro-delivery/real-smoke-<时间戳>`。
- 退出码：0 全部通过；1 有场景失败或清理未完成；2 参数错误；3 Kiro CLI 需要登录；4 Kiro 账户额度用尽。
- macOS 与 Linux 上用 `python3` 运行。

### 重新探测 ACP 契约

Kiro CLI 升级后，可用 `go run ./conformance/acpprobe` 对真实 kiro-cli 重新记录 ACP 形状（默认发送 3 个 prompt，`-no-prompt` 只做不消耗额度的演练），再按 [docs/CONTRACT.md](docs/CONTRACT.md) 更新契约与 `conformance/fakeacp/testdata/` 中的脱敏夹具。

### CI

`.github/workflows/ci.yml` 在指向 main 的 Pull Request 上运行，矩阵为 macos-arm64、macos-x64、windows-x64 与 linux-x64。每个平台运行 `go test ./...`、`go run ./conformance/runner`、构建、SDK 的 Manifest 校验与 `scripts/probe.mjs`；linux-x64 另外运行 `git diff --check`、`gofmt -l .`、`go vet ./...` 与发布脚本的单元测试。

### 本地问题分析与贡献

仓库带有 [`prism-plugin-maintainer`](.agents/skills/prism-plugin-maintainer/SKILL.md) Skill，用于在本地分析、修复和验证插件问题，无法解决时整理脱敏的 Issue 草稿。支持 `.agents/skills` 的智能体可以发现它，其他客户端可以让智能体直接阅读该文件。它默认只在本地准备修复或草稿，commit、推送、PR 与 Issue 都需要用户明确授权。公开提交与数据处理说明见 [SDK README](https://github.com/Rokid-Prism/prism-plugin-sdk#本地问题分析与贡献-skill)。

## 发布流程

发布遵循 Prism Plugin Registry 的流程：推送 `v<版本>` tag 后，`.github/workflows/release.yml` 在四个平台上构建并发布 GitHub Release；Registry 收到 `release.published` 事件后审核，结果以名为 Prism Plugin Registry 的 Check 写在 Release 的 tag 上，审核通过的 stable Release 才会出现在 Hub 与 Panel 的插件目录中。

### 首次发布前

1. 启用仓库的不可变 Release：在仓库 Settings 的 Releases 部分选择 Enable release immutability，或运行 `gh api -X PUT repos/<owner>/<repo>/immutable-releases`（需要仓库管理员权限），再用 `gh api repos/<owner>/<repo>/immutable-releases` 确认 `enabled` 为 `true`。该设置只对之后发布的 Release 生效，发布后的 tag 与资产不能再修改。
2. 安装 [prism-plugin-registry](https://github.com/apps/prism-plugin-registry) GitHub App，只选择本仓库。Registry 只接收已安装该 App 的仓库发出的 `release.published` 事件。
3. 把仓库地址与插件 ID `kiro` 提交给 Prism 维护者，申请进入审核。

### 发布一个版本

1. 确认 `pluginbridge-plugin.yaml` 与 `package.json` 的 `version` 相同，tag 为 `v<版本>`（例如 0.1.0 对应 `v0.1.0`），三者不一致时工作流失败。修改版本时，插件代码中的版本常量也要一起改。
2. 在 main 分支上，对包含要发布内容的提交打 tag 并推送：

   ```bash
   git tag v0.1.0
   git push origin v0.1.0
   ```

3. build job 在 macos-arm64、macos-x64、windows-x64 与 linux-x64 上分别运行 `go test ./...`、构建（Windows 带 `.exe`）、`scripts/verify-release.mjs`（核对 tag 与版本）、SDK 的 `validate-official-manifest` 与 `scripts/probe.mjs`，再用 `scripts/stage-release.mjs` 打包 `kiro-<版本>-<平台>.tar.gz`。平台包的根目录包含 Manifest、`package.json`、`README.md`、`LICENSE` 与 `bin/` 下的可执行文件，不含源码。
4. release job 用 SDK 的 `create-release-metadata` 生成 `plugin-release.json`，用 `conformance/validate_manifest` 按 SDK 的 `plugin-release.schema.json` 校验，再用 `verify-release.mjs --artifacts` 核对四个平台包的 SHA-256 与字节数。随后先以 draft 创建 Release 并上传全部资产，确认四个平台包与 `plugin-release.json` 都已完整上传，再把它发布为正式 Release（非 draft、非 prerelease）。
5. 工作流只使用 `GITHUB_TOKEN`。不要在仓库或 Actions 中配置 OSS、Registry webhook 或管理员凭据。

本地可以用 `node scripts/stage-release.mjs --platform <平台>` 预演打包，输出在 `release/`（已被 .gitignore 忽略）；`scripts/create-release-metadata.mjs` 调用锁定版本 SDK 中的同一个元数据脚本，用法见脚本开头的注释。

### 发布失败时

工作流不删除、不覆盖已有的 Release、tag 与资产，同名 Release（包括 draft）已存在时直接失败。发布失败后，保留已推送的 tag 与已上传的资产，在新分支上修复并把版本改为新的补丁版本（例如 0.1.1），合并后打新的 tag 重新发布。

## 已知限制

1. **Kiro IDE 不实时显示从 Prism 发起的对话。** 插件只通过 kiro-cli 工作，不操作 Kiro IDE 窗口。对话会保存在 Kiro 的会话记录中，但已经打开的 Kiro IDE 窗口不会刷新。

   规避方法：在 Prism Panel 中查看对话；回到电脑后，在 Kiro 客户端中重新打开该会话查看保存的记录。

2. **Prism 发起的任务进行中，Kiro IDE 与 Kiro CLI 不能在该会话发消息。** 任务进行期间插件持有该会话的占用，Kiro CLI 在该会话发消息会被拒，错误中写明持有方 prism-plugin-kiro（Kiro IDE 见第 4 条）。任务结束后插件立即关闭会话、释放占用；插件空闲时不占用任何会话。

   规避方法：等 Prism 中的任务结束，或在 Prism 中中断它，再在 Kiro CLI 中重新打开该会话继续。

3. **会话已在其他 Kiro 客户端打开时，Prism 返回 session_in_use。** 占用属于最先打开会话的 kiro-cli 进程，直到它关闭会话或退出。此时从 Prism 发送消息会被拒，提示“该会话正由其他 Kiro 客户端（<持有方名称>）打开，请先在那边关闭该会话，或在 Prism 中新建会话”；Kiro 不会因此调用模型。

   规避方法：在那个客户端中关闭该会话（例如退出正在使用它的 Kiro CLI），再在 Prism 中重试；或在 Prism 中新建会话。

4. **Kiro IDE 是否使用同一套占用机制未经测试。** 第 2、3 条已对 Kiro CLI 实测；Kiro IDE 是否遵守同一套占用记录没有测试，这两条对 Kiro IDE 不一定成立。

   规避方法：不要在 Kiro IDE 与 Prism 中同时操作同一个会话。需要在 Prism 中继续时，先在 Kiro IDE 中关闭该会话，或在 Prism 中新建会话。

5. **会话列表的运行状态不能说明其他客户端是否在运行任务。** 运行状态取自插件自己的 kiro-cli 进程读到的会话列表。实测另一个 Kiro CLI 进程中进行的任务，在 Prism 的会话列表中显示为空闲。Panel 端到端检查中，一个在 Kiro IDE 中使用的会话在 133 次目录刷新中有 85 次显示为运行中；没有逐次核对 Kiro IDE 当时是否在运行任务，原因也没有查明。会话列表只在 Prism 中有可以回复的审批时显示“待审批”；Kiro 报告会话在等待用户、而 Prism 没有可以回复的审批时（例如审批刚处理完、会话列表还没有更新），显示为运行中。

   规避方法：从 Prism 继续会话前，先确认电脑上没有在该会话中运行的任务。会话仍被 Kiro CLI 打开时，从 Prism 发送会返回 session_in_use（见第 3 条）；历史流中这类进行中的 Turn 标注为“可能仍在其他客户端进行”。

6. **不能在任务进行中追加消息。** Kiro CLI 3.7.0 与 3.8.0 都没有公布 `_session/steer`，同一会话有 Prism 发起的任务进行时，再发消息会返回 session_busy。审批时填写的补充说明也不会发给 Kiro：审批照常按所选动作处理，插件只记录一条中文日志。

   规避方法：等当前任务结束后再发送，或先中断任务再发送；补充说明在任务结束后作为新消息发送。

7. **推理强度只对部分模型提供。** Kiro 按模型公布推理强度选项。哪些模型有该选项由 Kiro 服务端下发的模型目录决定，可能随时间与账号变化，与 Kiro CLI 版本无关：最早的两次探测（Kiro CLI 3.7.0）中，目录里的 8 个模型都没有推理强度；同一天稍后的探测（仍是 3.7.0）起，目录变为 22 个模型，其中 13 个支持推理强度，3.8.0 复核时相同。实测会话模型为 claude-opus-5.5 时有 low、medium、high、xhigh、max 五档，为 auto 时没有。会话当前模型没有该选项时，Panel 不显示推理强度控件；草稿中的推理强度另有条件，见“使用说明”。

   规避方法：需要调节推理强度时，先把会话模型切换为有推理强度的模型（例如 claude-opus-5.5），会话详情中随即出现该控件。

8. **Kiro 默认 Autopilot，工具不经确认直接执行。** 此时 Kiro 不发出审批请求，Prism 中也就没有审批卡片。

   规避方法：先把会话权限切换为“修改前请求审批（Supervised）”，或在新建会话的草稿中选好，见“使用说明”。

9. **“总是允许”按 Kiro 默认的会话范围生效。** 选择 Always allow 或 Always deny 时，插件只回复所选选项，不附带授权范围，Kiro 按默认的会话范围记录这次选择。

   规避方法：需要在工作区或全局范围长期放行某类操作时，在 Kiro IDE 或 Kiro CLI 中授权。

10. **历史与事件中的图片只显示名称与类型。** 插件在事件与历史流中删去图片数据，只保留名称、MIME 类型与 kind=image；Kiro 没有提供名称时由插件生成，例如“图片 1”。

    规避方法：图片完整保存在 Kiro 的会话记录中，需要查看原图时，在电脑上的 Kiro 客户端中打开该会话。

11. **Kiro CLI 可能自动升级 V2 agent 配置。** Kiro CLI 3.6 及以上以 V3 引擎启动时，会按 `chat.enableAutoAgentUpgrade` 设置（未设置时视为开启）把 V2 格式的自定义 agent 配置就地升级为 V3 格式，并把原文件备份为 `.json.bak`。插件以 V3 引擎启动 kiro-cli，因此可能触发这一升级。

    规避方法：不希望自动升级时运行 `kiro-cli settings chat.enableAutoAgentUpgrade false`。说明见 Kiro 文档 [Upgrading agent configs](https://kiro.dev/docs/cli/v3/upgrade-agent/)。

12. **Hub 0.1.24 的 Agent 卡片不展示 Kiro 的结构化诊断。** Hub 0.1.24 只为内置了定位规则的插件（codex、hermes、dsh、claudecode、openclaw、opencode）在 Agent 卡片上展示结构化诊断；对 Kiro，Panel 只显示是否可用以及原因。卡片上的“Runtime 可用”也不是 Hub 探测插件得来的，不代表 Kiro CLI 已就绪。

    规避方法：按 Panel 显示的原因处理，见“常见问题”。要确认 Kiro CLI 是否就绪，开启远程访问后在 Panel 中查看 Kiro 是否可用，或按“查看插件日志”手动运行插件查看探测结果。插件仍按统一诊断协议上报完整诊断，供之后的 Hub 版本使用。

13. **以管理员身份运行时，kiro-cli 会输出提权警告。** kiro-cli 把警告写到 stderr，插件把它转记到自己的日志中，不影响使用。

    规避方法：以普通权限运行 Hub；确实需要管理员权限时，可用 `kiro-cli settings app.warnOnElevatedPrivileges false` 隐藏该警告。

14. **被中断的请求仍留在会话上下文中。** 中断只让 Kiro 停止当前任务，被中断的消息仍保存在会话中，下一轮回复可能先补答它，再回答新消息。两轮冒烟测试中都出现过：中断“逐条列出 1 到 400”之后发送新问题，模型先数完 1 到 400，才回答新问题。

    规避方法：中断后不再需要原来的请求时，在新消息中说明忽略之前被中断的请求，或在 Prism 中新建会话。

15. **插件进程意外重启后，Hub 可能沿用旧的会话详情。** Hub 0.1.24 在内存中缓存每个会话的详情，没有过期时间，只在 Hub 重新加载插件（例如重新安装插件）时清空。插件进程崩溃后，Hub 重新启动插件进程，但不清空缓存，旧详情一直保留到插件推送下一个带详情的事件。旧详情中有待处理的审批时，Hub 会拒绝从 Prism 发送的新消息。

    规避方法：在会话详情中做一次切换操作（之后可以再切回原来的设置），插件返回的详情会刷新 Hub 的缓存；或者重启 Hub。

16. **会话没有标题时，Panel 可能把 Kiro 的会话 ID 显示为标题。** 插件与 Hub 都没有该会话的标题时，Panel 可能显示形如 `sess_<uuid>` 的会话 ID。

    规避方法：在 Kiro 客户端中为会话设置标题（例如重命名）。Prism 订阅了该会话时，插件轮询到标题变化后会刷新 Hub 中的会话目录与详情。

17. **Prism Panel 目前没有重命名与删除的入口。** Panel 的“会话管理”只显示“正在开发中”。插件已支持这两项，并经真实环境冒烟测试验证；也经 Prism 云端控制接口验证过：重命名与删除请求由 Hub 路由到插件，Kiro 侧标题约 3.7 秒后变化，删除后约 3.9 秒会话从列表消失，Hub 日志没有警告。

    规避方法：在 Kiro IDE 或 Kiro CLI 中重命名或删除会话；Prism 订阅了该会话时，插件轮询到变化后更新 Prism 的会话列表。

18. **Prism 切换某个会话的设置时，正在打开它的其他 Kiro 客户端不会收到通知。** Kiro CLI 3.8.0 实测：不持有会话的进程也能切换会话的配置项（实测的是权限），新值写入会话，持有会话的进程收不到任何通知，可能继续使用切换前的设置。计划模式的切换没有测试。

    规避方法：在 Prism 中切换模型、推理强度、权限或计划模式之前，先在其他 Kiro 客户端中关闭该会话；或者切换之后，在那个客户端中重新打开该会话。

19. **kiro-cli 刚启动时，草稿中选择的推理强度可能不生效。** Kiro CLI 3.8.0 实测一次：kiro-cli 启动约 4 秒后的第一次新建会话，Kiro 还没有给出模型目录，新会话的设置中没有推理强度。这时插件不应用草稿中选择的推理强度，只记录一条中文警告，首条消息照常发送。

    规避方法：首条消息发出后，在会话详情中再切换一次推理强度。

20. **Prism Panel 目前不显示历史中的步骤，包括“用户追加”步骤与工具步骤。** 在真实的 steer 会话（其他 Kiro 客户端在任务进行中追加了一条消息，其中的 shell 工具调用被拒绝）上核对：插件输出正确，只有 1 个 Turn，助手消息的进度里有标题为“用户追加：……”的 status 步骤，也有状态为 failed 的工具步骤；Hub 0.1.24 的参考源码对步骤原样转发，不过滤、不改写。但 Panel 上看不到这两个步骤，也没有可展开的控件。Panel 为什么不显示没有查明，其他情形下的工具步骤是否显示没有逐一核对。该情形只出现在其他 Kiro 客户端在任务进行中追加消息时（插件自己不追加消息）。回复正文里仍能看到模型对追加内容的回应（Kiro 还会在回复里附上一段 `[STEERING …]` 说明）。

    规避方法：需要查看追加的消息与工具步骤时，在 Kiro IDE 或 Kiro CLI 中打开该会话。

21. **在 Kiro IDE 或 Kiro CLI 中新建的会话不会立刻出现在 Prism。** Hub 0.1.24 只在这些时机重新读取会话列表：Hub 连接或插件刷新时、Panel 发起的绑定与草稿开始时、Panel 发起的任务结束时。插件对已订阅会话的轮询不负责发现新会话。实测中，一个在 Kiro 中新建的会话约 14 分钟后才被 Hub 绑定，触发它的是随后在 Panel 中开始的草稿。

    规避方法：需要马上在 Prism 中使用该会话时，在 Panel 中发起一次操作（例如开始一个新会话的草稿）后再查看列表。

## 许可证

本项目以 [MIT 许可证](LICENSE) 发布。
