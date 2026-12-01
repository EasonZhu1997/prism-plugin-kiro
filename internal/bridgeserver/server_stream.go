package bridgeserver

// 本文件管理订阅（subscribe、subscribePlugin 与 unsubscribe）和历史流（readHistoryStream 与
// cancelHistoryStream）：每个流有自己的 context 与转发 goroutine，把适配器 channel 中的事件编码为
// plugin.event 或 history.stream 行写出。与 SDK 一致，流的 context 只在 unsubscribe 或 cancelHistoryStream、
// stdout 不可写或服务端关闭时取消；适配器关闭 channel 或历史流结束只让转发停止。

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// 事件转发的日志消息。
const (
	msgEventTooLarge     redact.Message = "事件超过 2 MiB 单行上限，已丢弃"
	msgEventEncodeFailed redact.Message = "事件无法编码，已丢弃"
)

// historyEventDropped 是历史流的终止事件（end 或 error）无法写出时，代替它结束该流的 error 事件文本。
const historyEventDropped = "历史记录事件超过 2 MiB 单行上限或无法编码，已丢弃"

// stream 是一个订阅或历史流。
type stream struct {
	id     string
	ctx    context.Context
	cancel context.CancelFunc
}

func (r *run) newStream(id string) *stream {
	ctx, cancel := context.WithCancel(r.life)
	return &stream{id: id, ctx: ctx, cancel: cancel}
}

// openStream 登记流并启动转发 goroutine。服务端已开始关闭时取消该流并返回 errServerClosed。同一 ID 已有流时
// 先取消旧流：Hub 每次都生成新的 ID，不会出现这种情况；SDK 此时会让两个流用同一 ID 同时转发。
func (r *run) openStream(table map[string]*stream, st *stream, forward func()) error {
	r.mu.Lock()
	if r.closing {
		r.mu.Unlock()
		st.cancel()
		return errServerClosed
	}
	old := table[st.id]
	table[st.id] = st
	r.wg.Add(1)
	r.mu.Unlock()
	if old != nil {
		old.cancel()
	}
	go func() {
		defer r.wg.Done()
		forward()
	}()
	return nil
}

// closeStream 取消并移除指定 ID 的流；没有该流时什么也不做，调用方与 SDK 一样仍回复成功。流的 context 在
// 回复写出之前取消，而事件只在 context 未取消时写出（见 lineWriter.write），因此回复之后不会再有该流的事件。
func (r *run) closeStream(table map[string]*stream, id string) {
	r.mu.Lock()
	st := table[id]
	delete(table, id)
	r.mu.Unlock()
	if st != nil {
		st.cancel()
	}
}

// subscribe 处理 adapter.subscribe。
func (r *run) subscribe(params json.RawMessage) (any, error) {
	var req struct {
		SubscriptionID string                     `json:"SubscriptionID"`
		Session        pluginbridge.NativeSession `json:"Session"`
	}
	if err := DecodeParams(params, &req); err != nil {
		return nil, err
	}
	if req.SubscriptionID == "" {
		req.SubscriptionID = newStreamID()
	}
	st := r.newStream(req.SubscriptionID)
	events, err := r.adapter.Subscribe(st.ctx, req.Session)
	if err != nil {
		st.cancel()
		return nil, err
	}
	if err := r.openStream(r.subs, st, func() { r.forwardPluginEvents(st, events) }); err != nil {
		return nil, err
	}
	return map[string]any{"subscribed": true, "subscription_id": req.SubscriptionID}, nil
}

// subscribePlugin 处理 adapter.subscribePlugin。与 SDK 一致，先解码参数再检查适配器是否实现该方法。
func (r *run) subscribePlugin(params json.RawMessage) (any, error) {
	var req struct {
		SubscriptionID string `json:"SubscriptionID"`
	}
	if err := DecodeParams(params, &req); err != nil {
		return nil, err
	}
	watcher, ok := r.adapter.(pluginbridge.PluginWideSubscriber)
	if !ok {
		return nil, notImplemented("subscribePlugin")
	}
	if req.SubscriptionID == "" {
		req.SubscriptionID = newStreamID()
	}
	st := r.newStream(req.SubscriptionID)
	events, err := watcher.SubscribePlugin(st.ctx)
	if err != nil {
		st.cancel()
		return nil, err
	}
	if err := r.openStream(r.subs, st, func() { r.forwardPluginEvents(st, events) }); err != nil {
		return nil, err
	}
	return map[string]any{"subscribed": true, "subscription_id": req.SubscriptionID}, nil
}

// readHistoryStream 处理 adapter.readHistoryStream。
func (r *run) readHistoryStream(params json.RawMessage) (any, error) {
	streamer, ok := r.adapter.(pluginbridge.HistoryStreamer)
	if !ok {
		return nil, notImplemented("readHistoryStream")
	}
	var req struct {
		Session pluginbridge.NativeSession        `json:"Session"`
		Request pluginbridge.HistoryStreamRequest `json:"Request"`
	}
	if err := DecodeParams(params, &req); err != nil {
		return nil, err
	}
	if req.Request.StreamID == "" {
		req.Request.StreamID = newStreamID()
	}
	st := r.newStream(req.Request.StreamID)
	events, err := streamer.ReadHistoryStream(st.ctx, req.Session, req.Request)
	if err != nil {
		st.cancel()
		return nil, err
	}
	if err := r.openStream(r.history, st, func() { r.forwardHistoryEvents(st, events) }); err != nil {
		return nil, err
	}
	return map[string]any{"stream_id": req.Request.StreamID}, nil
}

// forwardPluginEvents 把订阅的事件编码为 plugin.event 行写出，直到流取消、channel 关闭或 stdout 不可写。
// 无法编码或编码后达到单行上限的事件被丢弃并记录日志，之后的事件照常转发。
func (r *run) forwardPluginEvents(st *stream, events <-chan pluginbridge.PluginEvent) {
	for {
		select {
		case <-st.ctx.Done():
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			line, err := EncodePluginEvent(st.id, event)
			switch {
			case err != nil:
				r.log.Warn(msgEventEncodeFailed, redact.String("event", EventPluginEvent), redact.String("subscription_id", st.id),
					redact.String("type", event.Type), redact.Err(err))
				continue
			case len(line) >= MaxLineBytes:
				r.log.Warn(msgEventTooLarge, redact.String("event", EventPluginEvent), redact.String("subscription_id", st.id),
					redact.String("type", event.Type), redact.Int("bytes", len(line)))
				continue
			}
			if !r.emit(st, line) {
				return
			}
		}
	}
}

// forwardHistoryEvents 把历史流的事件编码为 history.stream 行写出；与 SDK 一致，写出 end 或 error 事件后停止。
// 无法写出的事件被丢弃并记录日志；被丢弃的是 end 或 error 时改发一条简短的 error 事件，让 Hub 结束该流。
func (r *run) forwardHistoryEvents(st *stream, events <-chan pluginbridge.HistoryStreamEvent) {
	for {
		select {
		case <-st.ctx.Done():
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			terminal := event.Type == "end" || event.Type == "error"
			line, err := EncodeHistoryStreamEvent(st.id, event)
			switch {
			case err != nil:
				r.log.Warn(msgEventEncodeFailed, redact.String("event", EventHistoryStream), redact.String("stream_id", st.id),
					redact.String("type", event.Type), redact.Err(err))
				line = nil
			case len(line) >= MaxLineBytes:
				r.log.Warn(msgEventTooLarge, redact.String("event", EventHistoryStream), redact.String("stream_id", st.id),
					redact.String("type", event.Type), redact.Int("bytes", len(line)))
				line = nil
			}
			if line == nil && terminal {
				// 替代事件只含固定文本与流 ID；流 ID 本身过长时它同样超限，只能丢弃。
				replacement, err := EncodeHistoryStreamEvent(st.id, pluginbridge.HistoryStreamEvent{Type: "error", Error: historyEventDropped})
				if err == nil && len(replacement) < MaxLineBytes {
					line = replacement
				}
			}
			if line != nil && !r.emit(st, line) {
				return
			}
			if terminal {
				return
			}
		}
	}
}

// emit 写出流的一行事件，流已取消或输出不可用时返回 false。输出不可用时与 SDK 一致结束该流，避免适配器
// 继续产生无法送达的事件。
func (r *run) emit(st *stream, line []byte) bool {
	if err := r.out.write(line, st.ctx); err != nil {
		st.cancel()
		return false
	}
	return true
}

// newStreamID 生成随机的 UUID v4 字符串，用于 Hub 没有提供 subscription_id 或 stream_id 的情形，格式与 SDK
// 使用的 uuid.NewString 相同（本包不直接依赖 github.com/google/uuid）。
func newStreamID() string {
	var b [16]byte
	// 自 Go 1.24 起 crypto/rand.Read 不会返回错误。
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
