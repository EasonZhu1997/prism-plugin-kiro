package kiro

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// Initialize_Result 没有 agentInfo，Agent_Diagnostic 的 actual_version 改取 `kiro-cli --version` 的输出
// （实测为 “kiro-cli 3.7.0”，需求 7.6）：定位到可执行文件后执行一次，按可执行文件缓存。

const (
	// versionDefaultTimeout 是执行一次 `kiro-cli --version` 的默认期限。
	versionDefaultTimeout = 5 * time.Second
	// versionWaitDelay 是期限到达、进程被结束之后等待输出管道关闭的最长时间（exec.Cmd.WaitDelay），
	// 避免子孙进程占住 stdout 时 Wait 一直不返回。
	versionWaitDelay = time.Second
	// versionMaxOutput 是读取 stdout 的字节上限，超出的部分丢弃；版本输出只有一行。
	versionMaxOutput = 64 << 10
	// versionMaxLen 是版本号的长度上限，更长的视为无法识别。
	versionMaxLen = 64
)

// 日志消息。
const (
	versionMsgRead   redact.Message = "已读取 Kiro CLI 版本"
	versionMsgFailed redact.Message = "无法读取 Kiro CLI 版本"
)

// versionNumber 匹配版本号：两到四段数字，可带预发布与构建后缀，例如 3.7.0、3.8.0-beta.1、3.7.0+abc。
const versionNumber = `(\d+(?:\.\d+){1,3}(?:-[0-9A-Za-z][0-9A-Za-z.-]*)?(?:\+[0-9A-Za-z][0-9A-Za-z.-]*)?)`

var (
	// versionLineRe 匹配 kiro-cli 的版本行：kiro-cli 3.7.0（实测）、Kiro CLI 3.7.0、kiro-cli version v3.7.0
	// 与 kiro-cli: 3.7.0；版本号之后可以有空白分隔的其他内容（例如构建信息）。
	versionLineRe = regexp.MustCompile(`(?i)^kiro(?:[ -]?cli)?(?:\s+version)?(?:\s*:\s*|\s+)v?` + versionNumber + `(?:\s|$)`)
	// versionOnlyRe 匹配只有版本号的行，例如 3.7.0 或 v3.7.0。
	versionOnlyRe = regexp.MustCompile(`(?i)^v?` + versionNumber + `$`)
	// versionValidRe 匹配恰好一个版本号，用来确认 actual_version 只含版本号。
	versionValidRe = regexp.MustCompile(`^` + versionNumber + `$`)
	// versionANSIRe 匹配终端转义序列（颜色、光标等）。
	versionANSIRe = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
)

// errVersionUnrecognized 表示输出中没有可识别的版本号。
var errVersionUnrecognized = errors.New("无法从 kiro-cli --version 的输出中识别版本号")

// ParseVersionOutput 从 `kiro-cli --version` 的输出中取出版本号，例如从 “kiro-cli 3.7.0” 取出 “3.7.0”。
// 优先取以 kiro-cli（或 Kiro CLI）开头的行；没有时取第一个只有版本号的行。终端转义序列、BOM 与 Windows
// 换行被忽略。无法识别，或版本号超过 64 个字符时返回错误。
func ParseVersionOutput(out string) (string, error) {
	text := strings.ToValidUTF8(out, "\uFFFD")
	text = versionANSIRe.ReplaceAllString(text, "")
	text = strings.ReplaceAll(text, "\uFEFF", "")
	only := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if m := versionLineRe.FindStringSubmatch(line); m != nil && len(m[1]) <= versionMaxLen {
			return m[1], nil
		}
		if only == "" {
			if m := versionOnlyRe.FindStringSubmatch(line); m != nil && len(m[1]) <= versionMaxLen {
				only = m[1]
			}
		}
	}
	if only != "" {
		return only, nil
	}
	return "", errVersionUnrecognized
}

// versionValid 报告 v 是否恰好是一个版本号（ParseVersionOutput 的结果总满足）。
func versionValid(v string) bool {
	return v != "" && len(v) <= versionMaxLen && versionValidRe.MatchString(v)
}

// VersionCheckerConfig 是 VersionChecker 的依赖，零值字段使用真实实现。测试注入执行函数与文件状态，
// 不调用真实的 kiro-cli。
type VersionCheckerConfig struct {
	// Run 执行 `<path> --version` 并返回 stdout 的内容，ctx 带有 Timeout 的期限。默认用 os/exec 执行，
	// stdin 与 stderr 接空设备：不读取插件自己的 stdin（那是 Hub 的 PluginBridge 管道），也不读取 stderr
	// （以管理员身份运行时 kiro-cli 会在 stderr 输出提权警告）；Windows 上不带控制台窗口运行（versionConfigure）。
	Run func(ctx context.Context, path string) ([]byte, error)
	// Stat 返回可执行文件的状态（跟随符号链接），默认 os.Stat。
	Stat func(string) (fs.FileInfo, error)
	// Timeout 是单次执行的期限，不大于 0 时为 5 秒。
	Timeout time.Duration
	// Redactor 脱敏错误说明，nil 时用 redact.Default()。
	Redactor *redact.Redactor
	// Logger 记录读取结果的变化，nil 时用 redact.DefaultLogger()。
	Logger *redact.Logger
}

// VersionChecker 执行 `kiro-cli --version` 并缓存结果，供 Agent_Diagnostic 的 actual_version 使用（需求 7.6）。
//
// 缓存按可执行文件：路径、修改时间与大小都与缓存的相同时直接返回缓存的版本号；路径变化，或文件被原地替换
// （例如 kiro-cli update）时重新执行。只缓存成功的结果，失败后下一次调用重新执行。同一时刻至多执行一个
// 子进程，并发的调用者等它结束后共用结果。并发安全。
//
// Version 会启动子进程并最长阻塞 Timeout，不要在 adapter.probe 的同步路径上调用：由 Supervisor 在启动
// kiro-cli 前后调用，把结果填进 DiagnosticInput.Version。读取结果变化时 VersionChecker 自己写中文日志，
// 调用方不必重复记录。
type VersionChecker struct {
	run     func(context.Context, string) ([]byte, error)
	stat    func(string) (fs.FileInfo, error)
	timeout time.Duration
	red     *redact.Redactor
	log     *redact.Logger

	// sem 是容量为 1 的通道，持有者正在执行 --version；等待它时可以被 ctx 打断。
	sem chan struct{}

	mu       sync.Mutex
	key      versionKey // 缓存的版本号对应的文件
	version  string     // 缓存的版本号；空表示没有缓存
	lastNote string     // 最近一次写入日志的结果，结果不变时不重复记录
}

// versionKey 标识一个可执行文件：路径相同而修改时间或大小不同，说明文件已被替换。
type versionKey struct {
	path    string
	modTime int64
	size    int64
}

// NewVersionChecker 返回按 cfg 读取版本的 VersionChecker。
func NewVersionChecker(cfg VersionCheckerConfig) *VersionChecker {
	c := &VersionChecker{
		run:     cfg.Run,
		stat:    cfg.Stat,
		timeout: cfg.Timeout,
		red:     cfg.Redactor,
		log:     cfg.Logger,
		sem:     make(chan struct{}, 1),
	}
	if c.run == nil {
		c.run = versionExec
	}
	if c.stat == nil {
		c.stat = os.Stat
	}
	if c.timeout <= 0 {
		c.timeout = versionDefaultTimeout
	}
	return c
}

// Version 返回 path 处 kiro-cli 报告的版本号，例如 “3.7.0”。文件与缓存的相同时直接返回缓存；否则执行
// `<path> --version`（至多 Timeout），成功后缓存。失败时返回已脱敏的中文错误：无法读取文件信息、执行失败
// 或超时、输出中没有版本号，或 ctx 已结束（满足 errors.Is(err, ctx.Err())）。
func (c *VersionChecker) Version(ctx context.Context, path string) (string, error) {
	if path == "" {
		return "", errors.New("kiro-cli 的路径为空，无法读取版本")
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("读取 Kiro CLI 版本之前 context 已结束：%w", err)
	}
	info, err := c.stat(path)
	if err != nil {
		err = fmt.Errorf("无法读取 kiro-cli 的文件信息：%s", c.red.Text(err.Error()))
		c.note(path, "", err, "")
		return "", err
	}
	key := versionKey{path: path, modTime: info.ModTime().UnixNano(), size: info.Size()}
	if v, ok := c.cached(key); ok {
		return v, nil
	}
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return "", fmt.Errorf("等待读取 Kiro CLI 版本时 context 已结束：%w", ctx.Err())
	}
	defer func() { <-c.sem }()
	if v, ok := c.cached(key); ok { // 等待期间另一个调用者已经读到
		return v, nil
	}
	v, output, err := c.runOnce(ctx, path)
	if err == nil {
		c.mu.Lock()
		c.key, c.version = key, v
		c.mu.Unlock()
	}
	c.note(path, v, err, output)
	return v, err
}

// cached 返回 key 对应的缓存版本号。
func (c *VersionChecker) cached(key versionKey) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version != "" && c.key == key {
		return c.version, true
	}
	return "", false
}

// runOnce 执行一次 --version 并解析输出，返回版本号与（截断后的）原始输出。只要输出中有版本号就算成功，
// 不看退出码：版本号只用于展示。
func (c *VersionChecker) runOnce(ctx context.Context, path string) (version, output string, err error) {
	rctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	out, runErr := c.run(rctx, path)
	if len(out) > versionMaxOutput {
		out = out[:versionMaxOutput]
	}
	output = string(out)
	if v, perr := ParseVersionOutput(output); perr == nil {
		return v, output, nil
	}
	switch {
	case ctx.Err() != nil:
		return "", output, fmt.Errorf("读取 Kiro CLI 版本时 context 已结束：%w", ctx.Err())
	case rctx.Err() != nil:
		return "", output, fmt.Errorf("执行 kiro-cli --version 超过 %s 仍未结束", c.timeout)
	case runErr != nil:
		return "", output, fmt.Errorf("执行 kiro-cli --version 失败：%s", c.red.Text(runErr.Error()))
	}
	return "", output, errVersionUnrecognized
}

// note 在读取结果与上次不同时写一条中文日志；路径与输出由 Logger 脱敏并截断。
func (c *VersionChecker) note(path, version string, err error, output string) {
	key := "ok\x00" + path + "\x00" + version
	if err != nil {
		key = "failed\x00" + path + "\x00" + err.Error()
	}
	c.mu.Lock()
	same := key == c.lastNote
	c.lastNote = key
	c.mu.Unlock()
	if same {
		return
	}
	if err == nil {
		c.log.Info(versionMsgRead, redact.String("version", version), redact.String("path", path))
		return
	}
	fields := []redact.Field{redact.String("path", path), redact.Err(err)}
	if s := strings.TrimSpace(output); s != "" {
		fields = append(fields, redact.String("output", s))
	}
	c.log.Warn(versionMsgFailed, fields...)
}

// versionExec 是默认的执行函数：以 os/exec 运行 `<path> --version`（versionCommand），只收集 stdout。
func versionExec(ctx context.Context, path string) ([]byte, error) {
	out := &versionOutput{}
	cmd := versionCommand(ctx, path, out)
	err := cmd.Run()
	return out.buf.Bytes(), err
}

// versionCommand 返回执行 `<path> --version` 的命令：stdout 写入 out，stdin 与 stderr 为 nil，即接空设备；ctx 结束时
// 结束该进程，之后至多再等 versionWaitDelay 关闭输出管道。平台相关的设置由 versionConfigure 完成（Windows 上不带
// 控制台窗口运行）。
func versionCommand(ctx context.Context, path string, out io.Writer) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Stdout = out
	cmd.WaitDelay = versionWaitDelay
	versionConfigure(cmd)
	return cmd
}

// versionOutput 收集 stdout，超过 versionMaxOutput 的部分丢弃，不让异常的输出占用内存。
type versionOutput struct {
	buf bytes.Buffer
}

func (o *versionOutput) Write(p []byte) (int, error) {
	if room := versionMaxOutput - o.buf.Len(); room > 0 {
		if len(p) > room {
			o.buf.Write(p[:room])
		} else {
			o.buf.Write(p)
		}
	}
	return len(p), nil
}
