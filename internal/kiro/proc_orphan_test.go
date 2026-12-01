//go:build windows || unix

package kiro

// 本文件测试平台相关的孤儿防护（任务 14.2；需求 4.12、4.13）中两个平台共用的部分，平台相关的测试与工具在
// proc_windows_test.go 与 proc_unix_test.go 中：
//
//   - 插件被强制结束后 kiro-cli 在 10 秒内退出：以辅助进程作为插件运行 Supervisor（使用本平台的钩子），强制结束
//     辅助进程，等它启动的 fake-kiro-cli 退出（Windows 与 Unix 各一个测试，见平台文件）。
//   - Close 的 Interrupt 与 Kill：fake-kiro-cli 不理会 stdin 关闭时，Close 经本平台的句柄在 5 秒内结束它（真实时间）。
//   - 进程树：Kill 结束 kiro-cli 及其子孙进程；kiro-cli 先于子孙进程退出时，Release 结束残留的子孙进程。
//
// 辅助进程是重新启动的测试二进制（main_test.go 的 TestMain 按 KIRO_INTERNAL_TEST_HELPER 运行对应的入口），就绪后
// 在 stdout 输出一行 procTestReadyPrefix 加 pid；stdin 关闭（测试进程已退出）或存活超过 procTestHelperLifetime 时
// 自行退出，测试异常时也不会一直残留。测试辅助以 procTest 为前缀命名。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// 辅助进程的入口（mainTestHelperEnv 的取值）。
const (
	procTestHelperPlugin = "procTestPlugin" // 作为插件运行 Supervisor
	procTestHelperTree   = "procTestTree"   // 进程树中的“kiro-cli”：启动一个子进程
	procTestHelperSleep  = "procTestSleep"  // 进程树中的子进程：只是等待
)

// 传给插件辅助进程的环境变量。
const (
	procTestEnvFakeCLI   = "KIRO_PROC_TEST_FAKE_CLI"   // fake-kiro-cli 的路径
	procTestEnvScenario  = "KIRO_PROC_TEST_SCENARIO"   // fake-kiro-cli 的场景（JSON）
	procTestEnvRecordDir = "KIRO_PROC_TEST_RECORD_DIR" // fake-kiro-cli 的记录目录
)

const (
	// procTestReadyPrefix 是辅助进程就绪消息的前缀，后接一个 pid。
	procTestReadyPrefix = "procTest ready pid="
	// procTestOrphanDeadline 是插件进程结束后 kiro-cli 必须退出的期限（需求 4.13）。
	procTestOrphanDeadline = 10 * time.Second
	// procTestHelperLifetime 是辅助进程的最长存活时间。
	procTestHelperLifetime = time.Minute
	// procTestTreeWait 是等待进程退出的上限。
	procTestTreeWait = 5 * time.Second
	// procTestStillRunning 是确认进程仍在运行的观察时长。
	procTestStillRunning = 300 * time.Millisecond
	// procTestStubbornMs 是不理会 stdin 关闭的 fake-kiro-cli 自行退出之前的时长（场景的 exitAfterMs）：测试异常、没有
	// 结束它时，fake-kiro-cli 也不会一直残留。
	procTestStubbornMs = 60_000
)

// procTestStubbornScenario 返回不理会 stdin 关闭的 fake-kiro-cli 场景：60 秒内不会自行退出，只能被结束。
func procTestStubbornScenario() *fakeacp.Scenario {
	return &fakeacp.Scenario{Quiet: true, IgnoreStdinEOF: true, ExitAfterMs: procTestStubbornMs}
}

func init() {
	mainTestHelpers[procTestHelperPlugin] = procTestRunPlugin
	mainTestHelpers[procTestHelperTree] = procTestRunTree
	mainTestHelpers[procTestHelperSleep] = procTestRunSleep
}

// ---- 辅助进程 ----

// procTestRunPlugin 是插件辅助进程：以 fake-kiro-cli 为 kiro-cli 运行 Supervisor，使用本平台的孤儿防护钩子。
// 初始化完成且诊断转为 ready 之后在 stdout 输出 kiro-cli 的 pid，然后等待被强制结束。
func procTestRunPlugin() int {
	var (
		mu       sync.Mutex
		cliPID   int
		adoptErr error
	)
	adopt := procAdopt
	procAdopt = func(cmd *exec.Cmd) (procHandle, error) {
		h, err := adopt(cmd)
		mu.Lock()
		cliPID, adoptErr = cmd.Process.Pid, err
		mu.Unlock()
		return h, err
	}
	exe := os.Getenv(procTestEnvFakeCLI)
	logger := redact.NewLogger(os.Stderr, redact.New())
	sup := NewSupervisor(SupervisorConfig{
		Locator: NewLocator(LocatorConfig{Logger: logger, Getenv: func(key string) string {
			if key == EnvKiroCLI {
				return exe
			}
			return ""
		}}),
		Logger: logger,
		Env: []string{
			fakeacp.EnvScenarioJSON + "=" + os.Getenv(procTestEnvScenario),
			fakeacp.EnvRecordDir + "=" + os.Getenv(procTestEnvRecordDir),
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), supTestTimeout)
	defer cancel()
	if _, _, err := sup.Conn(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "启动 kiro-cli 失败：%v\n", err)
		return 1
	}
	// 等诊断转为 ready：Supervisor 自己发起的 session/list 已经完成，fake-kiro-cli 没有进行中的请求，之后不会再写
	// stdout（Unix 上插件结束之后再写 stdout，fake-kiro-cli 会被 SIGPIPE 结束，而不是读到 EOF 后自行退出）。
	for !sup.Report().Available {
		if ctx.Err() != nil {
			fmt.Fprintln(os.Stderr, "等待诊断转为 ready 超时")
			return 1
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	pid, err := cliPID, adoptErr
	mu.Unlock()
	if err != nil {
		fmt.Fprintf(os.Stderr, "孤儿防护的钩子失败：%v\n", err)
		return 1
	}
	fmt.Printf("%s%d\n", procTestReadyPrefix, pid)
	procTestAwaitEnd()
	return 0
}

// procTestRunTree 是进程树测试中的“kiro-cli”：启动一个子进程（procTestSleep），在 stdout 输出子进程的 pid，然后
// 等待被结束。
func procTestRunTree() int {
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "取得测试二进制的路径失败：%v\n", err)
		return 1
	}
	child := exec.Command(self)
	child.Env = append(os.Environ(), mainTestHelperEnv+"="+procTestHelperSleep)
	// 子进程的 stdio 接空设备，不持有测试进程的管道。
	if err := child.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "启动子进程失败：%v\n", err)
		return 1
	}
	fmt.Printf("%s%d\n", procTestReadyPrefix, child.Process.Pid)
	procTestAwaitEnd()
	return 0
}

// procTestRunSleep 是进程树中的子进程：不读 stdin，只等待 procTestHelperLifetime，在此之前只能由句柄结束。
func procTestRunSleep() int {
	time.Sleep(procTestHelperLifetime)
	return 0
}

// procTestAwaitEnd 等待辅助进程被结束：stdin 关闭（测试进程已退出）或存活超过 procTestHelperLifetime 时返回。
func procTestAwaitEnd() {
	eof := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(eof)
	}()
	select {
	case <-eof:
	case <-time.After(procTestHelperLifetime):
	}
}

// ---- 测试进程一侧 ----

// procTestExecutable 返回测试二进制的路径。
func procTestExecutable(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("取得测试二进制的路径失败：%v", err)
	}
	return exe
}

// procTestStart 启动辅助进程 cmd 并返回它的 stdout。cmd 的 stdin 保持打开到测试结束：辅助进程在 stdin 关闭时退出。
func procTestStart(t *testing.T, cmd *exec.Cmd) io.Reader {
	t.Helper()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("建立辅助进程的 stdin 失败：%v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("建立辅助进程的 stdout 失败：%v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动辅助进程失败：%v", err)
	}
	t.Cleanup(func() { _ = stdin.Close() })
	return stdout
}

// procTestReadPID 读取辅助进程的就绪消息，返回其中的 pid。
func procTestReadPID(t *testing.T, stdout io.Reader, what string) int {
	t.Helper()
	type result struct {
		pid int
		err error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil {
			ch <- result{err: fmt.Errorf("没有读到就绪消息：%w", err)}
			return
		}
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), procTestReadyPrefix)
		if !ok {
			ch <- result{err: fmt.Errorf("无法识别的输出 %q", line)}
			return
		}
		pid, err := strconv.Atoi(rest)
		ch <- result{pid: pid, err: err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("%s没有就绪：%v", what, res.err)
		}
		return res.pid
	case <-time.After(supTestTimeout):
		t.Fatalf("等待%s就绪超时", what)
		return 0
	}
}

// procTestPlugin 是作为插件运行 Supervisor 的辅助进程。
type procTestPlugin struct {
	cmd    *exec.Cmd
	stderr *supTestLogBuf
	cliPID int // 它启动的 fake-kiro-cli 的 pid
	once   sync.Once
}

// procTestStartPlugin 启动插件辅助进程，等它以场景 sc 完成 fake-kiro-cli 的初始化；fake-kiro-cli 的记录写到 records。
func procTestStartPlugin(t *testing.T, sc *fakeacp.Scenario, records string) *procTestPlugin {
	t.Helper()
	exe := mainTestFakeCLIPath(t)
	var scenario bytes.Buffer
	if err := json.Compact(&scenario, sc.JSON()); err != nil {
		t.Fatalf("编码场景失败：%v", err)
	}
	cmd := exec.Command(procTestExecutable(t))
	cmd.Env = append(os.Environ(),
		mainTestHelperEnv+"="+procTestHelperPlugin,
		procTestEnvFakeCLI+"="+exe,
		procTestEnvScenario+"="+scenario.String(),
		procTestEnvRecordDir+"="+records,
	)
	p := &procTestPlugin{cmd: cmd, stderr: &supTestLogBuf{}}
	cmd.Stderr = p.stderr
	cmd.WaitDelay = procTestTreeWait
	stdout := procTestStart(t, cmd)
	t.Cleanup(func() {
		p.kill()
		if t.Failed() {
			t.Logf("插件辅助进程的日志：\n%s", p.stderr.String())
		}
	})
	p.cliPID = procTestReadPID(t, stdout, "插件辅助进程")
	return p
}

// kill 强制结束插件辅助进程并回收它，可以重复调用。
func (p *procTestPlugin) kill() {
	p.once.Do(func() {
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
	})
}

// procTestRecords 读取 fake-kiro-cli 写在 records 中的记录，并确认只以固定参数启动过一个 kiro-cli。
func procTestRecords(t *testing.T, records string) *fakeacp.Log {
	t.Helper()
	l, err := fakeacp.ReadLogDir(records)
	if err != nil {
		t.Fatalf("读取 Fake 的记录失败：%v", err)
	}
	if starts := l.Starts(); len(starts) != 1 || !slices.Equal(starts[0].Args, supervisorArgs) {
		t.Fatalf("应以 %v 启动一个 kiro-cli，实际 %+v", supervisorArgs, starts)
	}
	return l
}

// procTestTree 是经本平台的钩子启动的“kiro-cli”（procTestTree 辅助进程）及其子进程。
type procTestTree struct {
	cmd        *exec.Cmd
	h          procHandle
	grandchild *procTestProcess
	waitOnce   sync.Once
	waited     chan struct{}
}

// procTestStartTree 像 Supervisor.spawn 一样经 procConfigure 与 procAdopt 启动“kiro-cli”，等它启动子进程。
func procTestStartTree(t *testing.T) *procTestTree {
	t.Helper()
	cmd := exec.Command(procTestExecutable(t))
	cmd.Env = append(os.Environ(), mainTestHelperEnv+"="+procTestHelperTree)
	stderr := &supTestLogBuf{}
	cmd.Stderr = stderr
	cmd.WaitDelay = procTestTreeWait
	procConfigure(cmd)
	stdout := procTestStart(t, cmd)
	h, err := procAdopt(cmd)
	if err != nil || h == nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("procAdopt 失败：%v", err)
	}
	tree := &procTestTree{cmd: cmd, h: h, waited: make(chan struct{})}
	t.Cleanup(func() {
		_ = h.Kill()
		select {
		case <-tree.wait():
		case <-time.After(procTestTreeWait):
			t.Errorf("清理时“kiro-cli”没有退出")
		}
		h.Release()
		if t.Failed() {
			t.Logf("进程树辅助进程的输出：\n%s", stderr.String())
		}
	})
	tree.grandchild = procTestWatch(t, procTestReadPID(t, stdout, "进程树辅助进程"))
	return tree
}

// wait 在后台回收“kiro-cli”（只启动一次），返回它退出之后关闭的通道。读完就绪消息之后才能调用：Wait 会关闭 stdout。
func (tr *procTestTree) wait() <-chan struct{} {
	tr.waitOnce.Do(func() {
		go func() {
			_ = tr.cmd.Wait()
			close(tr.waited)
		}()
	})
	return tr.waited
}

// 覆盖：需求 4.12、4.13（句柄作用于整个进程树：Kill 结束 kiro-cli 及其子孙进程，Windows 上结束整个 Job，Unix 上
// 向整个进程组发 SIGKILL；kiro-cli 先于子孙进程退出时，Release 结束残留的子孙进程；释放之后 Interrupt 与 Kill
// 不做任何事）
func TestProcHandleEndsProcessTree(t *testing.T) {
	if testing.Short() {
		t.Skip("短测试模式下跳过需要子进程的测试")
	}
	t.Run("Kill 结束整个进程树", func(t *testing.T) {
		tree := procTestStartTree(t)
		if err := tree.h.Kill(); err != nil {
			t.Fatalf("Kill 失败：%v", err)
		}
		select {
		case <-tree.wait():
		case <-time.After(procTestTreeWait):
			t.Fatal("Kill 之后“kiro-cli”没有退出")
		}
		if !tree.grandchild.waitExit(procTestTreeWait) {
			t.Fatal("Kill 之后“kiro-cli”的子进程没有退出")
		}
		tree.h.Release()
		if err := tree.h.Interrupt(); err != nil {
			t.Errorf("释放之后 Interrupt 应不做任何事：%v", err)
		}
		if err := tree.h.Kill(); err != nil {
			t.Errorf("释放之后 Kill 应不做任何事：%v", err)
		}
	})

	t.Run("Release 结束残留的子孙进程", func(t *testing.T) {
		tree := procTestStartTree(t)
		// 只结束“kiro-cli”本身，它的子进程留在 Job 或进程组中。
		if err := tree.cmd.Process.Kill(); err != nil {
			t.Fatalf("结束“kiro-cli”失败：%v", err)
		}
		select {
		case <-tree.wait():
		case <-time.After(procTestTreeWait):
			t.Fatal("“kiro-cli”没有退出")
		}
		if tree.grandchild.waitExit(procTestStillRunning) {
			t.Fatal("只结束“kiro-cli”本身时，它的子进程不应随之退出")
		}
		tree.h.Release()
		if !tree.grandchild.waitExit(procTestTreeWait) {
			t.Fatal("Release 之后残留的子进程没有退出")
		}
	})
}

// 覆盖：需求 4.12（kiro-cli 不理会 stdin 关闭时，Close 经本平台的句柄在 5 秒内结束它，真实时间：Unix 上在期限的
// 2/5 处由 Interrupt 向进程组发 SIGTERM；Windows 上 Interrupt 不做任何事，在期限的 4/5 处由 Kill 结束整个 Job）
func TestProcCloseEndsCLIIgnoringStdin(t *testing.T) {
	r := supTestNewRig(t, procTestStubbornScenario(), func(c *SupervisorConfig) { c.Clock = SystemClock() })
	if _, _, err := r.sup.Conn(supTestContext(t)); err != nil {
		t.Fatalf("Conn 失败：%v", err)
	}
	supTestEventually(t, func() bool { return r.sup.Report().Available }, "诊断转为 ready")
	r.sup.mu.Lock()
	p := r.sup.proc
	r.sup.mu.Unlock()
	if p == nil {
		t.Fatal("没有正在运行的 kiro-cli")
	}
	procTestWantPlatformHandle(t, p.handle)

	exitedAt := make(chan time.Time, 1)
	go func() {
		<-p.exited
		exitedAt <- time.Now()
	}()
	start := time.Now()
	if err := r.sup.Close(); err != nil {
		t.Fatalf("Close 失败：%v", err)
	}
	select {
	case at := <-exitedAt:
		if d := at.Sub(start); d > DefaultCloseTimeout {
			t.Errorf("Close 开始 %v 之后 kiro-cli 才结束，超过 5 秒", d)
		} else {
			t.Logf("Close 开始 %v 之后 kiro-cli 结束", d.Round(time.Millisecond))
		}
	case <-time.After(time.Second):
		t.Fatal("Close 返回时 kiro-cli 应已结束")
	}
	procTestWantClosedBy(t, r, p)
	if logs := r.logs.String(); strings.Contains(logs, string(supMsgSignalFailed)) ||
		strings.Contains(logs, string(supMsgAdoptFailed)) {
		t.Errorf("不应出现孤儿防护失败或结束进程失败的日志：\n%s", logs)
	}
	if exits := r.recordLog().Exits(); len(exits) != 0 {
		t.Errorf("kiro-cli 不理会 stdin 关闭，不应自行退出：%+v", exits)
	}
}
