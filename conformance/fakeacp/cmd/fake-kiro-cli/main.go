// Command fake-kiro-cli 是 Fake_ACP_Agent 的可执行入口：接受与 kiro-cli 相同的参数
// （acp --agent-engine=v3 与 --version），按环境变量 FAKEACP_SCENARIO 或 FAKEACP_SCENARIO_JSON
// 指定的场景模拟 Kiro CLI 的 ACP 行为，记录写到 FAKEACP_RECORD_DIR。
package main

import (
	"os"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

func main() {
	os.Exit(fakeacp.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
}
