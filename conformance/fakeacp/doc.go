// Package fakeacp 实现 Fake_ACP_Agent：可编排行为的假 Kiro CLI（kiro-cli acp --agent-engine=v3），
// 在测试与一致性套件中替代真实的 Kiro_CLI。线上形状以 docs/CONTRACT.md 与 testdata/ 下的脱敏夹具
// 为准；本包不复用 internal/kiro 的类型，避免插件与 Fake 两侧犯同样的错。
//
// 两种用法：
//
//   - 进程内：NewWorld 按场景创建共享的会话存储（相当于 ~/.kiro），World.Spawn 启动一个进程内实例
//     （相当于启动一次 kiro-cli），经 io.Pipe 暴露 Stdin、Stdout 与 Stderr。同一个 World 中的多个实例
//     共享会话与会话占用，可以模拟多个 kiro-cli 进程争用同一个会话。World.Log 返回全部实例的记录。
//   - 可执行文件：cmd/fake-kiro-cli 接受与 kiro-cli 相同的参数（acp --agent-engine=v3 与 --version），
//     场景由环境变量 FAKEACP_SCENARIO（文件路径）或 FAKEACP_SCENARIO_JSON（JSON 文本）指定；设置
//     FAKEACP_RECORD_DIR 时，每个进程把记录写成该目录下的一个 JSONL 文件，测试用 ReadLogDir 读取。
//     每个进程都从场景的初始状态开始，进程之间不共享会话。
//
// 记录（Record）覆盖收到的每个请求、通知与回复，发出的每个响应、通知与请求，以及会话的打开与关闭
// （session/new、session/load 与 session/close 配对，进程退出视为关闭），供测试断言“未调用 Kiro_CLI”
// “只调用已公布方法”、调用顺序与“空闲时没有打开的会话”。
//
// 会话占用（Session_Lease）按实测建模：最先以 session/new 或 session/load 打开会话的实例持有占用，
// 直到 session/close 或实例退出；其他实例仍能加载、读取历史与重命名，但 session/prompt 会以 -32000
// SessionHeldElsewhereError 拒绝。场景也可以声明会话已被其他客户端（例如 Kiro IDE）持有。
package fakeacp
