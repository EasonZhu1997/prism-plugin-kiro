package kiro

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// VersionChecker 的单元测试注入执行函数与文件状态，不调用真实的 kiro-cli；最后一个测试用 fake-kiro-cli
// 走一遍真实的 os/exec 与 os.Stat。路径中的家目录是合成值 diagTestHome。

// 覆盖：需求 7.6（从 kiro-cli --version 的输出中取出版本号：实测格式与常见变体；无法识别时报错）
func TestParseVersionOutput(t *testing.T) {
	ok := []struct{ name, out, want string }{
		{"实测格式", "kiro-cli 3.7.0\n", "3.7.0"},
		{"Windows 换行", "kiro-cli 3.7.0\r\n", "3.7.0"},
		{"没有换行", "kiro-cli 3.7.0", "3.7.0"},
		{"预发布版本", "kiro-cli 3.8.0-beta.2\n", "3.8.0-beta.2"},
		{"构建后缀", "kiro-cli 3.7.0+20261126.abc\n", "3.7.0+20261126.abc"},
		{"版本号后有构建信息", "kiro-cli 3.7.0 (abc1234 2026-11-20)\n", "3.7.0"},
		{"产品名写法", "Kiro CLI 3.7.0\n", "3.7.0"},
		{"带 version 与 v 前缀", "kiro-cli version v3.7.1\n", "3.7.1"},
		{"冒号分隔", "kiro-cli: 3.7.0\n", "3.7.0"},
		{"BOM 与终端转义", "\ufeff\x1b[1mkiro-cli\x1b[0m 3.7.0\n", "3.7.0"},
		{"前面有其他输出", "Warning: Kiro CLI is running as Administrator.\n\nkiro-cli 3.7.0\n", "3.7.0"},
		{"只有版本号", "  3.7.0  \n", "3.7.0"},
		{"版本行优先于只有版本号的行", "1.2.3\nkiro-cli 3.7.0\n", "3.7.0"},
		{"两段版本号", "kiro-cli 4.0\n", "4.0"},
	}
	for _, c := range ok {
		t.Run(c.name, func(t *testing.T) {
			got, err := ParseVersionOutput(c.out)
			if err != nil || got != c.want {
				t.Fatalf("ParseVersionOutput(%q) = %q, %v，期望 %q", c.out, got, err, c.want)
			}
			if !versionValid(got) {
				t.Fatalf("解析结果 %q 应是版本号", got)
			}
		})
	}
	bad := []struct{ name, out string }{
		{"空输出", ""},
		{"只有空白", " \r\n\t\n"},
		{"只有程序名", "kiro-cli\n"},
		{"不是版本号", "kiro-cli unknown\n"},
		{"参数错误", "error: unexpected argument '--version' found\n"},
		{"其他程序", "kiro-cli-chat 1.2.3\n"},
		{"没有程序名的日期", "Updated 2026.11.29\n"},
		{"版本号过长", "kiro-cli 1.2.3-" + strings.Repeat("a", 80) + "\n"},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			if got, err := ParseVersionOutput(c.out); err == nil {
				t.Fatalf("ParseVersionOutput(%q) = %q，期望错误", c.out, got)
			}
		})
	}
}

// diagTestFileInfo 是注入 VersionChecker 的文件状态，只有修改时间与大小有意义。
type diagTestFileInfo struct {
	mod  int64
	size int64
}

func (i diagTestFileInfo) Name() string       { return "kiro-cli" }
func (i diagTestFileInfo) Size() int64        { return i.size }
func (i diagTestFileInfo) Mode() fs.FileMode  { return 0o755 }
func (i diagTestFileInfo) ModTime() time.Time { return time.Unix(i.mod, 0) }
func (i diagTestFileInfo) IsDir() bool        { return false }
func (i diagTestFileInfo) Sys() any           { return nil }

// diagTestVersionRig 是注入了内存文件状态与假执行函数的 VersionChecker，日志写入 log。
type diagTestVersionRig struct {
	vc  *VersionChecker
	log *bytes.Buffer

	mu    sync.Mutex
	files map[string]diagTestFileInfo
	outs  map[string]string // 各路径 --version 的 stdout
	errs  map[string]error  // 各路径执行返回的错误
	runs  []string          // 依次执行过的路径
}

func newDiagTestVersionRig() *diagTestVersionRig {
	r := &diagTestVersionRig{
		log:   &bytes.Buffer{},
		files: map[string]diagTestFileInfo{},
		outs:  map[string]string{},
		errs:  map[string]error{},
	}
	red := diagTestRedactor()
	r.vc = NewVersionChecker(VersionCheckerConfig{
		Run:      r.run,
		Stat:     r.stat,
		Redactor: red,
		Logger:   redact.NewLogger(r.log, red),
	})
	return r
}

func (r *diagTestVersionRig) stat(p string) (fs.FileInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fi, ok := r.files[p]
	if !ok {
		return nil, &fs.PathError{Op: "CreateFile", Path: p, Err: fs.ErrNotExist}
	}
	return fi, nil
}

func (r *diagTestVersionRig) run(_ context.Context, p string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs = append(r.runs, p)
	return []byte(r.outs[p]), r.errs[p]
}

// install 放置（或原地替换）一个可执行文件，并设定它的 --version 输出。
func (r *diagTestVersionRig) install(p string, mod, size int64, out string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files[p] = diagTestFileInfo{mod: mod, size: size}
	r.outs[p] = out
	delete(r.errs, p)
}

func (r *diagTestVersionRig) runCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.runs)
}

// expect 调用 Version，断言结果与累计执行次数。
func (r *diagTestVersionRig) expect(t *testing.T, p, want string, wantRuns int) {
	t.Helper()
	got, err := r.vc.Version(context.Background(), p)
	if err != nil || got != want {
		t.Fatalf("Version(%q) = %q, %v，期望 %q", p, got, err, want)
	}
	if n := r.runCount(); n != wantRuns {
		t.Fatalf("累计执行 --version %d 次，期望 %d 次", n, wantRuns)
	}
}

// 覆盖：需求 7.6（定位到可执行文件后执行一次 --version 并按可执行文件缓存：文件不变时不再执行；
// kiro-cli update 原地替换（修改时间或大小变化）与路径变化时重新执行；日志不含用户目录）
func TestVersionCheckerCache(t *testing.T) {
	r := newDiagTestVersionRig()
	a := diagTestHome + `\AppData\Local\Kiro-Cli\kiro-cli.exe`
	b := `C:\tools\kiro-cli.exe`

	r.install(a, 1, 100, "kiro-cli 3.7.0\n")
	r.expect(t, a, "3.7.0", 1)
	r.expect(t, a, "3.7.0", 1)

	r.install(a, 2, 120, "kiro-cli 3.8.0\n") // kiro-cli update 覆盖：修改时间与大小都变
	r.expect(t, a, "3.8.0", 2)
	r.install(a, 3, 120, "kiro-cli 3.8.1\n") // 只有修改时间变
	r.expect(t, a, "3.8.1", 3)
	r.install(a, 3, 121, "kiro-cli 3.8.2\n") // 只有大小变
	r.expect(t, a, "3.8.2", 4)
	r.expect(t, a, "3.8.2", 4)

	r.install(b, 3, 121, "kiro-cli 3.9.0\n") // 路径变化
	r.expect(t, b, "3.9.0", 5)
	r.expect(t, b, "3.9.0", 5)
	r.expect(t, a, "3.8.2", 6) // 换回原来的路径同样重新执行

	logs := r.log.String()
	if n := strings.Count(logs, string(versionMsgRead)); n != 6 {
		t.Errorf("读取日志 %d 条，期望每次执行 1 条（共 6 条）：\n%s", n, logs)
	}
	if strings.Contains(strings.ToLower(logs), "alice") || !strings.Contains(logs, `path=~`) {
		t.Errorf("日志应记录路径，且家目录脱敏为 ~：\n%s", logs)
	}
}

// 覆盖：需求 7.6、20.4（失败不缓存，修复后重新执行；输出中有版本号时不看退出码；错误说明是中文且已脱敏；
// 同样的失败只记录一次日志）
func TestVersionCheckerFailures(t *testing.T) {
	r := newDiagTestVersionRig()
	p := diagTestHome + `\bin\kiro-cli.exe`

	for i := 0; i < 2; i++ {
		_, err := r.vc.Version(context.Background(), p)
		if err == nil || !strings.Contains(err.Error(), "文件信息") || strings.Contains(err.Error(), "alice") {
			t.Fatalf("文件不存在时应返回脱敏的中文错误：%v", err)
		}
	}
	if n := r.runCount(); n != 0 {
		t.Fatalf("文件不存在时不应执行 --version，执行了 %d 次", n)
	}

	r.install(p, 1, 10, "")
	r.errs[p] = errors.New("fork/exec " + p + ": Access is denied.")
	_, err := r.vc.Version(context.Background(), p)
	if err == nil || !strings.Contains(err.Error(), "执行 kiro-cli --version 失败") ||
		!strings.Contains(err.Error(), `~\bin\kiro-cli.exe`) || strings.Contains(err.Error(), "alice") {
		t.Fatalf("执行失败时应返回脱敏的中文错误：%v", err)
	}

	r.install(p, 1, 10, "kiro-cli version unknown\n")
	if _, err := r.vc.Version(context.Background(), p); !errors.Is(err, errVersionUnrecognized) {
		t.Fatalf("输出中没有版本号时应返回 errVersionUnrecognized：%v", err)
	}
	r.install(p, 1, 10, "kiro-cli 3.7.0\n") // 失败的结果没有缓存：同一个文件再次执行
	r.expect(t, p, "3.7.0", 3)

	r.install(p, 2, 10, "kiro-cli 3.7.1\n")
	r.errs[p] = errors.New("exit status 1")
	r.expect(t, p, "3.7.1", 4)

	if _, err := r.vc.Version(context.Background(), ""); err == nil {
		t.Fatal("空路径应返回错误")
	}

	logs := r.log.String()
	if n := strings.Count(logs, string(versionMsgFailed)); n != 3 {
		t.Errorf("失败日志 %d 条，期望 3 条（相同的失败只记录一次）：\n%s", n, logs)
	}
	if !strings.Contains(logs, "unknown") {
		t.Errorf("无法识别时日志应带上输出：\n%s", logs)
	}
	if strings.Contains(strings.ToLower(logs), "alice") {
		t.Errorf("日志含用户目录：\n%s", logs)
	}
}

// 覆盖：需求 7.6（单次执行有期限，默认 5 秒；超时后返回中文错误；调用方的 ctx 已结束时不执行）
func TestVersionCheckerTimeout(t *testing.T) {
	if d := NewVersionChecker(VersionCheckerConfig{}); d.timeout != 5*time.Second || d.run == nil || d.stat == nil {
		t.Fatalf("默认配置：timeout=%v run=%v stat=%v", d.timeout, d.run != nil, d.stat != nil)
	}

	var calls atomic.Int32
	vc := NewVersionChecker(VersionCheckerConfig{
		Run: func(ctx context.Context, _ string) ([]byte, error) {
			calls.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		},
		Stat:    func(string) (fs.FileInfo, error) { return diagTestFileInfo{mod: 1, size: 1}, nil },
		Timeout: 50 * time.Millisecond,
		Logger:  redact.NewLogger(io.Discard, nil),
	})
	start := time.Now()
	_, err := vc.Version(context.Background(), "/opt/kiro/kiro-cli")
	if err == nil || !strings.Contains(err.Error(), "超过") {
		t.Fatalf("超时应返回中文错误：%v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("超时后 %v 才返回", elapsed)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := vc.Version(ctx, "/opt/kiro/kiro-cli"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx 已结束时应返回 context.Canceled：%v", err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("执行了 %d 次，期望只有超时的那 1 次", n)
	}
}

// 覆盖：需求 7.6（同一时刻至多执行一次 --version：并发的调用者等它结束后共用结果；等待期间 ctx 结束的调用者
// 立即返回）
func TestVersionCheckerConcurrent(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	var calls atomic.Int32
	vc := NewVersionChecker(VersionCheckerConfig{
		Run: func(ctx context.Context, _ string) ([]byte, error) {
			calls.Add(1)
			started <- struct{}{}
			select {
			case <-release:
				return []byte("kiro-cli 3.7.0\n"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		Stat:    func(string) (fs.FileInfo, error) { return diagTestFileInfo{mod: 1, size: 1}, nil },
		Timeout: 30 * time.Second,
		Logger:  redact.NewLogger(io.Discard, nil),
	})
	const p = "/opt/kiro/kiro-cli"
	type result struct {
		v   string
		err error
	}
	results := make(chan result, 2)
	call := func() {
		v, err := vc.Version(context.Background(), p)
		results <- result{v, err}
	}

	go call()
	<-started // 第一个调用者正在执行 --version
	go call()
	select {
	case r := <-results:
		t.Fatalf("--version 结束之前就有调用者返回：%+v", r)
	case <-time.After(100 * time.Millisecond):
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := vc.Version(ctx, p); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("等待期间 ctx 结束应返回 context.DeadlineExceeded：%v", err)
	}

	close(release)
	for i := 0; i < 2; i++ {
		select {
		case r := <-results:
			if r.err != nil || r.v != "3.7.0" {
				t.Fatalf("Version = %q, %v", r.v, r.err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("放行后调用者没有返回")
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("执行了 %d 次 --version，期望 1 次", n)
	}
}

// diagTestCopyFile 把 src 复制到 dst（可执行权限）。
func diagTestCopyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatal(err)
	}
}

// 覆盖：需求 7.6（端到端：用真实的 os/exec 与 os.Stat 执行 fake-kiro-cli --version，得到 3.7.0；同一文件命中
// 缓存，输出变化也不重新执行；换一个路径、或文件的修改时间变化时重新执行）
func TestVersionCheckerFakeCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("短测试模式下跳过构建 fake-kiro-cli")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	dir := t.TempDir()
	exe, err := fakeacp.BuildCLI(ctx, filepath.Join(dir, "a"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeacp.EnvScenarioJSON, "") // 使用默认场景，与本机环境变量无关
	t.Setenv(fakeacp.EnvScenario, "")

	plain := NewVersionChecker(VersionCheckerConfig{Timeout: 30 * time.Second, Logger: redact.NewLogger(io.Discard, nil)})
	if v, err := plain.Version(ctx, exe); err != nil || v != "3.7.0" {
		t.Fatalf("默认配置的 Version = %q, %v，期望 3.7.0", v, err)
	}

	var runs atomic.Int32
	vc := NewVersionChecker(VersionCheckerConfig{
		Run: func(ctx context.Context, p string) ([]byte, error) {
			runs.Add(1)
			return versionExec(ctx, p)
		},
		Timeout: 30 * time.Second,
		Logger:  redact.NewLogger(io.Discard, nil),
	})
	expect := func(p, want string, wantRuns int32) {
		t.Helper()
		v, err := vc.Version(ctx, p)
		if err != nil || v != want {
			t.Fatalf("Version(%s) = %q, %v，期望 %q", filepath.Base(filepath.Dir(p)), v, err, want)
		}
		if n := runs.Load(); n != wantRuns {
			t.Fatalf("累计执行 %d 次，期望 %d 次", n, wantRuns)
		}
	}
	expect(exe, "3.7.0", 1)
	t.Setenv(fakeacp.EnvScenarioJSON, `{"version":"3.8.1"}`)
	expect(exe, "3.7.0", 1) // 文件没变：命中缓存

	other := filepath.Join(dir, "b", fakeacp.ExeName())
	diagTestCopyFile(t, exe, other)
	expect(other, "3.8.1", 2) // 路径变化
	expect(other, "3.8.1", 2)

	t.Setenv(fakeacp.EnvScenarioJSON, `{"versionOutput":"kiro-cli 3.9.0"}`)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(other, later, later); err != nil {
		t.Fatal(err)
	}
	expect(other, "3.9.0", 3) // 原地替换（修改时间变化）
}
