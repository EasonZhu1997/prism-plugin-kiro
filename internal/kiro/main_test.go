package kiro

// 本文件是 internal/kiro 包唯一的 TestMain（任务 14.1）：在运行测试之前构建一次 fake-kiro-cli，供需要真实子进程的
// 测试使用（进程监管，以及之后任务 14.2 的孤儿防护）；并支持把测试二进制当作辅助进程运行。TestMain 只做这两件事，
// 照常调用 m.Run 并以其结果退出，不改变同包其他测试的行为：构建失败时只有调用 mainTestFakeCLIPath 的测试失败，
// 短测试模式（-short）下不构建，这些测试被跳过。测试辅助以 mainTest 为前缀命名。

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// mainTestHelperEnv 设为 mainTestHelpers 中的某个名称时，测试二进制作为辅助进程运行：TestMain 不构建 fake-kiro-cli、
// 不运行任何测试，调用该名称对应的函数并以其返回值退出。辅助进程的 stdout 与 stderr 不会混入测试框架的输出。
//
// 用法（例如任务 14.2：在辅助进程中运行 Supervisor，再强制结束辅助进程，断言 kiro-cli 随之退出）：在测试文件的 init
// 中注册 mainTestHelpers["名称"] = func() int { ... }，再以 exec.Command(os.Args[0]) 启动测试二进制，环境变量中加上
// mainTestHelperEnv=名称，以及辅助进程需要的其他参数（例如 mainTestFakeCLIPath 返回的路径）。
const mainTestHelperEnv = "KIRO_INTERNAL_TEST_HELPER"

// mainTestHelpers 是辅助进程的入口，键为 mainTestHelperEnv 的取值，返回值为辅助进程的退出码。
var mainTestHelpers = map[string]func() int{}

var (
	// mainTestFakeCLI 是 TestMain 构建的 fake-kiro-cli 的路径；mainTestFakeCLIErr 不为 nil 时不可用。
	mainTestFakeCLI    string
	mainTestFakeCLIErr error
)

// mainTestBuildTimeout 是构建 fake-kiro-cli 的期限（首次构建可能需要编译依赖）。
const mainTestBuildTimeout = 5 * time.Minute

func TestMain(m *testing.M) {
	if name := os.Getenv(mainTestHelperEnv); name != "" {
		os.Exit(mainTestRunHelper(name))
	}
	flag.Parse() // testing.Short 需要先解析参数
	cleanup := mainTestBuildFakeCLI()
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// mainTestRunHelper 运行名为 name 的辅助进程入口。
func mainTestRunHelper(name string) int {
	fn := mainTestHelpers[name]
	if fn == nil {
		fmt.Fprintf(os.Stderr, "未知的测试辅助进程：%s\n", name)
		return 2
	}
	return fn()
}

// mainTestBuildFakeCLI 把 fake-kiro-cli 构建到临时目录，返回删除该目录的函数。失败时记下原因，不中断测试。
func mainTestBuildFakeCLI() (cleanup func()) {
	if testing.Short() {
		mainTestFakeCLIErr = errors.New("短测试模式下不构建 fake-kiro-cli")
		return func() {}
	}
	dir, err := os.MkdirTemp("", "kiro-test-fake-cli-")
	if err != nil {
		mainTestFakeCLIErr = fmt.Errorf("创建临时目录失败：%w", err)
		return func() {}
	}
	ctx, cancel := context.WithTimeout(context.Background(), mainTestBuildTimeout)
	defer cancel()
	mainTestFakeCLI, mainTestFakeCLIErr = fakeacp.BuildCLI(ctx, dir)
	// Windows 上仍在运行的进程会锁住可执行文件，删除失败时留给系统清理临时目录。
	return func() { _ = os.RemoveAll(dir) }
}

// mainTestFakeCLIPath 返回 TestMain 构建的 fake-kiro-cli 的路径。短测试模式下跳过调用它的测试；构建失败时让测试失败。
func mainTestFakeCLIPath(t testing.TB) string {
	t.Helper()
	if testing.Short() {
		t.Skip("短测试模式下跳过需要 fake-kiro-cli 子进程的测试")
	}
	if mainTestFakeCLIErr != nil {
		t.Fatalf("构建 fake-kiro-cli 失败：%v", mainTestFakeCLIErr)
	}
	return mainTestFakeCLI
}
