package redact

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

var fixedTime = time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

func newTestLogger(r *Redactor) (*Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	l := NewLogger(&buf, r)
	l.now = func() time.Time { return fixedTime }
	return l, &buf
}

// 覆盖：需求 20.1（中文日志按行写入注入的 writer，格式固定，带来源标识）
func TestLoggerFormat(t *testing.T) {
	l, buf := newTestLogger(New())
	l.Warn("丢弃无法解析的 ACP 输出行", Int("bytes", 42), String("method", "session/load"))
	l.Info("会话已关闭", Bool("loaded", false), Duration("elapsed", 1500*time.Millisecond))
	l.Error("启动 Kiro CLI 失败", Int("attempt", 5))
	want := "time=2026-11-30T10:00:00.000Z level=WARN msg=\"丢弃无法解析的 ACP 输出行\" plugin=kiro bytes=42 method=session/load\n" +
		"time=2026-11-30T10:00:00.000Z level=INFO msg=会话已关闭 plugin=kiro loaded=false elapsed=1.5s\n" +
		"time=2026-11-30T10:00:00.000Z level=ERROR msg=\"启动 Kiro CLI 失败\" plugin=kiro attempt=5\n"
	if got := buf.String(); got != want {
		t.Fatalf("日志输出\n got: %q\nwant: %q", got, want)
	}
}

// 覆盖：需求 20.2、20.4（字符串字段与错误先脱敏；零值字段与 nil 错误被忽略）
func TestLoggerRedactsFields(t *testing.T) {
	l, buf := newTestLogger(New(`C:\Users\alice`))
	l.Error("启动 Kiro CLI 失败",
		String("path", `C:\Users\alice\AppData\Local\Kiro-Cli\kiro-cli.exe`),
		String("account", "alice@example.com"),
		Err(errors.New(`open C:\Users\alice\x: access_token=abc123 denied`)),
		Err(nil),
		Field{},
	)
	got := buf.String()
	for _, want := range []string{
		`path=~\AppData\Local\Kiro-Cli\kiro-cli.exe`,
		"account=" + emailPlaceholder,
		"error=" + strconv.Quote(`open ~\x: access_token=`+tokenPlaceholder+` denied`),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("日志缺少 %q：%q", want, got)
		}
	}
	for _, leaked := range []string{"alice", "abc123"} {
		if strings.Contains(got, leaked) {
			t.Errorf("日志泄露了 %q：%q", leaked, got)
		}
	}
	if n := strings.Count(got, "error="); n != 1 {
		t.Errorf("nil 错误不应输出字段，error= 出现 %d 次", n)
	}
}

// 覆盖：需求 20.2（字符串字段限长；值中的换行不会伪造出新的日志行）
func TestLoggerFieldLimits(t *testing.T) {
	l, buf := newTestLogger(New())
	l.Warn("字段限长", String("detail", strings.Repeat("中", 1000)))
	l.Warn("换行转义", String("reason", "a\nlevel=ERROR msg=伪造"))
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("应有 2 行日志，得到 %d 行：%q", len(lines), buf.String())
	}
	_, value, _ := strings.Cut(lines[0], "detail=")
	if n := utf8.RuneCountInString(value); n != maxFieldRunes || !strings.HasSuffix(value, truncMarker) {
		t.Errorf("字段值应截断为 %d 个字符并以截断标记结尾，得到 %d 个字符", maxFieldRunes, n)
	}
	if !strings.Contains(lines[1], `reason="a\nlevel=ERROR msg=伪造"`) {
		t.Errorf("换行应被转义：%q", lines[1])
	}
}

// 覆盖：需求 20.3（Kiro stderr 经脱敏与截断后转写；空白行不记录）
func TestLoggerKiroStderr(t *testing.T) {
	l, buf := newTestLogger(New(`C:\Users\alice`))
	l.KiroStderr("Warning: " + `C:\Users\alice\x` + " access_token=abc123\r\n")
	l.KiroStderr("   \r\n")
	l.KiroStderr(strings.Repeat("中", 3000))
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("应有 2 行日志（空白行不记录），得到 %d 行：%q", len(lines), buf.String())
	}
	want := `level=INFO msg="Kiro CLI 诊断输出" plugin=kiro stderr=` + strconv.Quote(`Warning: ~\x access_token=`+tokenPlaceholder)
	if !strings.Contains(lines[0], want) {
		t.Errorf("转写结果\n got: %q\nwant 包含: %q", lines[0], want)
	}
	_, value, _ := strings.Cut(lines[1], "stderr=")
	if n := utf8.RuneCountInString(value); n != MaxStderrLineRunes {
		t.Errorf("超长的 stderr 行应截断为 %d 个字符，得到 %d 个", MaxStderrLineRunes, n)
	}
}

// 覆盖：需求 20.1（并发写日志时每条日志各占完整的一行）
func TestLoggerConcurrent(t *testing.T) {
	l, buf := newTestLogger(New())
	const workers, perWorker = 32, 50
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				l.Info("并发写入", Int("worker", w), Int("seq", i))
			}
		}()
	}
	wg.Wait()
	lineRe := regexp.MustCompile(`^time=\S+ level=INFO msg=并发写入 plugin=kiro worker=(\d+) seq=(\d+)$`)
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != workers*perWorker {
		t.Fatalf("应有 %d 行日志，得到 %d 行", workers*perWorker, len(lines))
	}
	seen := map[string]bool{}
	for _, line := range lines {
		m := lineRe.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("日志行被交织或格式错误：%q", line)
		}
		seen[fmt.Sprintf("%s/%s", m[1], m[2])] = true
	}
	if len(seen) != workers*perWorker {
		t.Fatalf("应有 %d 条不同的日志，得到 %d 条", workers*perWorker, len(seen))
	}
}

// 覆盖：需求 20.1（默认写 stderr；nil *Logger 等同于 DefaultLogger()）
func TestLoggerDefaults(t *testing.T) {
	var nilLogger *Logger
	if nilLogger.orDefault() != DefaultLogger() {
		t.Error("nil Logger 应使用 DefaultLogger()")
	}
	if l := NewLogger(nil, nil); l.red != Default() {
		t.Error("未指定 Redactor 时应使用 Default()")
	}
}
