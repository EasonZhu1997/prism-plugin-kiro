package bridgeserver

// 本文件负责写出：lineWriter 串行化全部 stdout 写入，respond 把处理结果编码为响应行，并保证每行小于
// MaxLineBytes。错误消息在编码前经 internal/redact 脱敏（需求 20.4）。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// 写出过程的日志消息。
const (
	msgResponseTooLarge redact.Message = "响应超过 2 MiB 单行上限，已改为返回错误"
	msgErrorTruncated   redact.Message = "错误消息过长，已截断后返回"
	msgResponseDropped  redact.Message = "响应无法控制在 2 MiB 单行上限内，已丢弃"
	msgWriteFailed      redact.Message = "写入 stdout 失败，之后不再写出"
)

const (
	// maxErrorMessageBytes 是错误消息使响应达到单行上限时截断保留的字节数。JSON 转义最多把一个字节写成
	// 6 个字节，截断后的消息编码后不超过 1.5 MiB。
	maxErrorMessageBytes = 256 * 1024
	// truncatedSuffix 标注被截断的错误消息。
	truncatedSuffix = "…（已截断）"
)

// errOutputClosed 表示 Run 已返回，不再写出。
var errOutputClosed = errors.New("PluginBridge 服务端已停止写出")

// lineWriter 串行化全部 stdout 写入：每行在互斥量保护下一次写出，行与行不会交织（等价于 SDK 的
// lockedEncoder）。编码在加锁之前完成，锁只覆盖写出本身。
type lineWriter struct {
	mu     sync.Mutex
	out    io.Writer
	log    *redact.Logger
	failed error // 第一次写入失败的错误，受 mu 保护；之后不再写出

	// closed 在 Run 返回前置位。它不经 mu：卡在 Write 中的 goroutine 持有 mu 时，Run 仍能返回。
	closed atomic.Bool
}

// write 写出一整行（含结尾换行）。guard 不为 nil 时只在它未取消时写出，检查与写出在同一把锁内完成：
// 先取消 guard、再写出的行（例如 unsubscribe 的响应）之后，不会再出现受该 guard 约束的行。
func (w *lineWriter) write(line []byte, guard context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed.Load() {
		return errOutputClosed
	}
	if w.failed != nil {
		return w.failed
	}
	if guard != nil {
		if err := guard.Err(); err != nil {
			return err
		}
	}
	if _, err := w.out.Write(line); err != nil {
		w.failed = err
		w.log.Error(msgWriteFailed, redact.Err(err))
		return err
	}
	return nil
}

// close 停止写出，之后的 write 都返回 errOutputClosed。
func (w *lineWriter) close() {
	w.closed.Store(true)
}

// respond 写出一条请求的响应；响应无法控制在单行上限内时不写出（只在 id 本身过长时发生）。
func (r *run) respond(id string, payload any, err error) {
	if line := r.responseLine(id, payload, err); line != nil {
		_ = r.out.write(line, nil)
	}
}

// responseLine 按 SDK 的顺序编码响应：处理出错时为失败响应；载荷无法编码时为 encode_error 失败响应；
// 编码后的行达到 MaxLineBytes 时同样改为 encode_error 失败响应，并记录日志。
func (r *run) responseLine(id string, payload any, err error) []byte {
	if err != nil {
		return r.errorLine(id, err)
	}
	line, err := EncodeResponse(id, payload)
	if err != nil {
		return r.errorLine(id, NewError(CodeEncodeError, err.Error()))
	}
	if len(line) >= MaxLineBytes {
		r.log.Warn(msgResponseTooLarge, redact.String("id", id), redact.Int("bytes", len(line)))
		return r.errorLine(id, NewError(CodeEncodeError, fmt.Sprintf("响应过大：编码后有 %d 字节，超过 Hub 的 2 MiB 单行上限，已改为返回错误", len(line))))
	}
	return line
}

// errorLine 编码失败响应：error.code 取 CodeOf(err)，即带错误码的错误写入自己的错误码、其余错误为
// adapter_error；error.message 为脱敏后的 err.Error()。消息使该行达到 MaxLineBytes 时截断消息；仍然超限
// （id 本身过长）时返回 nil。
func (r *run) errorLine(id string, err error) []byte {
	code := CodeOf(err)
	message := r.redactor.Text(err.Error())
	line := EncodeErrorResponse(id, NewError(code, message))
	if len(line) < MaxLineBytes {
		return line
	}
	r.log.Warn(msgErrorTruncated, redact.String("id", id), redact.String("code", code), redact.Int("bytes", len(line)))
	line = EncodeErrorResponse(id, NewError(code, truncateUTF8(message, maxErrorMessageBytes)+truncatedSuffix))
	if len(line) < MaxLineBytes {
		return line
	}
	r.log.Error(msgResponseDropped, redact.Int("id_bytes", len(id)), redact.Int("bytes", len(line)))
	return nil
}

// truncateUTF8 把 s 截断到不超过 limit 个字节，不切开多字节字符。
func truncateUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}
