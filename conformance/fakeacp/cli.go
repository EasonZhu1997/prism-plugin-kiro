package fakeacp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// CLIPackage 是可执行入口 fake-kiro-cli 的包路径。
const CLIPackage = "github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp/cmd/fake-kiro-cli"

// ExeName 返回当前平台上 fake-kiro-cli 的文件名（Windows 上带 .exe）。
func ExeName() string {
	if runtime.GOOS == "windows" {
		return "fake-kiro-cli.exe"
	}
	return "fake-kiro-cli"
}

// Main 是可执行入口 fake-kiro-cli 的实现，返回进程退出码。场景来自 FAKEACP_SCENARIO_JSON 或
// FAKEACP_SCENARIO，记录写到 FAKEACP_RECORD_DIR（或场景的 recordDir），闸门目录取 FAKEACP_GATE_DIR
// （或场景的 gateDir）。getenv 通常为 os.Getenv。
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	sc, err := scenarioFromEnv(getenv)
	if err != nil {
		fmt.Fprintf(stderr, "fake-kiro-cli：场景无效：%v\n", err)
		return 2
	}
	recordDir := nonEmpty(getenv(EnvRecordDir), sc.RecordDir)
	gateDir := nonEmpty(getenv(EnvGateDir), sc.GateDir)
	w, err := newWorld(sc, worldOptions{recordDir: recordDir, gateDir: gateDir})
	if err != nil {
		fmt.Fprintf(stderr, "fake-kiro-cli：%v\n", err)
		return 2
	}
	defer w.rec.close()
	pid := os.Getpid()
	in := newInstance(w, fmt.Sprintf("p%d", pid), pid, args, stdin, stdout, stderr)
	in.run()
	return in.exitCode
}

func scenarioFromEnv(getenv func(string) string) (*Scenario, error) {
	if text := getenv(EnvScenarioJSON); text != "" {
		return ParseScenario([]byte(text))
	}
	if path := getenv(EnvScenario); path != "" {
		return LoadScenario(path)
	}
	return &Scenario{}, nil
}

// BuildCLI 用 go build 把 fake-kiro-cli 构建到 dir，返回可执行文件路径。供需要真实子进程的测试
// （例如进程监管与一致性套件）在 TestMain 中调用。
func BuildCLI(ctx context.Context, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	out := filepath.Join(dir, ExeName())
	goTool := "go"
	if root := os.Getenv("GOROOT"); root != "" {
		candidate := filepath.Join(root, "bin", "go")
		if runtime.GOOS == "windows" {
			candidate += ".exe"
		}
		if _, err := os.Stat(candidate); err == nil {
			goTool = candidate
		}
	}
	cmd := exec.CommandContext(ctx, goTool, "build", "-o", out, CLIPackage)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("构建 fake-kiro-cli 失败：%v\n%s", err, buf.String())
	}
	return out, nil
}
