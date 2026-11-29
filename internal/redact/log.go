package redact

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

// Message 是一条日志的消息，应写成中文常量（例如 redact.Message("丢弃无法解析的 ACP 输出行")）。
// 它是独立的类型，string 变量不能直接传入，避免把消息正文、提示词或模型回复当作日志消息；
// 会话 ID、方法名、字节数、耗时与错误等动态信息放进 Field。
type Message string

// Field 是日志的一项结构化元数据。字符串值（String、Err）输出前经 Redactor 脱敏，
// 并截断到 maxFieldRunes 个字符以内；数值、布尔与时长原样输出。零值 Field 被忽略。
type Field struct {
	key  string
	val  slog.Value
	text bool
}

// maxFieldRunes 是单个字符串字段值的字符（rune）上限，含截断标记。
const maxFieldRunes = 512

// String 返回字符串字段。只用于标识符、方法名、路径与错误码一类的元数据，不要传入消息正文。
func String(key, value string) Field {
	return Field{key: key, val: slog.StringValue(value), text: true}
}

// Int 返回整数字段。
func Int(key string, value int) Field { return Field{key: key, val: slog.IntValue(value)} }

// Bool 返回布尔字段。
func Bool(key string, value bool) Field { return Field{key: key, val: slog.BoolValue(value)} }

// Duration 返回时长字段。
func Duration(key string, value time.Duration) Field {
	return Field{key: key, val: slog.DurationValue(value)}
}

// Err 返回键为 error 的字段，值为 err.Error()；err 为 nil 时返回被忽略的零值 Field。
func Err(err error) Field {
	if err == nil {
		return Field{}
	}
	return Field{key: "error", val: slog.StringValue(err.Error()), text: true}
}

// msgKiroStderr 是转写 Kiro CLI stderr 时的日志消息。
const msgKiroStderr Message = "Kiro CLI 诊断输出"

// Logger 把中文运行日志按行写到一个 io.Writer（默认 stderr，需求 20.1），格式与 log/slog 的
// TextHandler 相同，每行带 plugin=kiro 以便在 Hub 的日志中区分来源。消息与字符串字段先经
// Redactor 脱敏（需求 20.2）。多个 goroutine 可以同时使用同一个 Logger，每条日志一次写出，
// 行与行不会交织。nil *Logger 等同于 DefaultLogger()。
type Logger struct {
	h   slog.Handler
	red *Redactor
	now func() time.Time
}

// NewLogger 返回写到 w 的 Logger。w 为 nil 时写 os.Stderr，r 为 nil 时用 Default()。
func NewLogger(w io.Writer, r *Redactor) *Logger {
	if w == nil {
		w = os.Stderr
	}
	if r == nil {
		r = Default()
	}
	h := slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo})
	return &Logger{
		h:   h.WithAttrs([]slog.Attr{slog.String("plugin", "kiro")}),
		red: r,
		now: time.Now,
	}
}

var defaultLogger = sync.OnceValue(func() *Logger { return NewLogger(os.Stderr, Default()) })

// DefaultLogger 返回写 os.Stderr、用 Default() 脱敏的共享 Logger。
func DefaultLogger() *Logger { return defaultLogger() }

// Info 写一条 INFO 日志。
func (l *Logger) Info(msg Message, fields ...Field) { l.log(slog.LevelInfo, msg, fields) }

// Warn 写一条 WARN 日志。
func (l *Logger) Warn(msg Message, fields ...Field) { l.log(slog.LevelWarn, msg, fields) }

// Error 写一条 ERROR 日志。
func (l *Logger) Error(msg Message, fields ...Field) { l.log(slog.LevelError, msg, fields) }

// KiroStderr 把 Kiro CLI 的一行 stderr 经 Redactor.StderrLine 转写为一条 INFO 日志（字段 stderr，
// 内容不超过 MaxStderrLineRunes 个字符，需求 20.3）。空白行不记录。
func (l *Logger) KiroStderr(line string) {
	l = l.orDefault()
	s := l.red.StderrLine(line)
	if strings.TrimSpace(s) == "" {
		return
	}
	l.write(slog.LevelInfo, string(msgKiroStderr), slog.String("stderr", s))
}

func (l *Logger) orDefault() *Logger {
	if l == nil {
		return DefaultLogger()
	}
	return l
}

func (l *Logger) log(level slog.Level, msg Message, fields []Field) {
	l = l.orDefault()
	attrs := make([]slog.Attr, 0, len(fields))
	for _, f := range fields {
		if f.key == "" {
			continue
		}
		v := f.val
		if f.text {
			v = slog.StringValue(truncateRunes(l.red.Text(v.String()), maxFieldRunes))
		}
		attrs = append(attrs, slog.Attr{Key: f.key, Value: v})
	}
	l.write(level, l.red.Text(string(msg)), attrs...)
}

// write 交给 slog.TextHandler 输出：它在内部加锁，把整行一次写入 writer，并给含空格、引号、
// 等号或控制字符的值加引号转义，因此值中的换行不会伪造出新的日志行。
func (l *Logger) write(level slog.Level, msg string, attrs ...slog.Attr) {
	r := slog.NewRecord(l.now(), level, msg, 0)
	r.AddAttrs(attrs...)
	_ = l.h.Handle(context.Background(), r)
}
