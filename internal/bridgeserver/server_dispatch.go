package bridgeserver

// 本文件是 PluginBridge v4 的方法表，与 SDK stdio_server.go 的 StdioServer.handle 逐项对应：可选方法按 SDK
// 接口做类型断言，检查与参数解码的先后顺序、参数结构体（含匿名结构体的字段与标签）以及“未实现”与“未知方法”
// 的错误文本都与 SDK 相同，因而解码错误与 SDK 逐字节一致。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

// methodClose 是关闭插件的请求方法。
const methodClose = "adapter.close"

// invoke 按方法选择交给适配器的 context 并执行请求，context 的规则见 Server 的说明。
func (r *run) invoke(req Request) (any, error) {
	switch req.Method {
	case "adapter.waitForRun":
		return r.waitForRun(req.Params)
	case "adapter.subscribe":
		return r.subscribe(req.Params)
	case "adapter.subscribePlugin":
		return r.subscribePlugin(req.Params)
	case "adapter.readHistoryStream":
		return r.readHistoryStream(req.Params)
	case methodClose:
		return r.closeAdapter()
	default:
		ctx, cancel := context.WithTimeout(r.life, r.timeout)
		defer cancel()
		return r.call(ctx, req.Method, req.Params)
	}
}

// call 处理带期限的请求。
func (r *run) call(ctx context.Context, method string, params json.RawMessage) (any, error) {
	adapter := r.adapter
	switch method {
	case "adapter.probe":
		return adapter.Probe(ctx)
	case "adapter.discover":
		return adapter.Discover(ctx)
	case "adapter.startSessionWithMessage":
		starter, ok := adapter.(pluginbridge.SessionStarter)
		if !ok {
			return nil, notImplemented("startSessionWithMessage")
		}
		var req pluginbridge.StartSessionWithMessageRequest
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		return starter.StartSessionWithMessage(ctx, req)
	case "adapter.openDraft":
		opener, ok := adapter.(pluginbridge.DraftOpener)
		if !ok {
			return nil, notImplemented("openDraft")
		}
		var req pluginbridge.DraftOpenRequest
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		return opener.OpenDraft(ctx, req)
	case "adapter.controlDraft":
		controller, ok := adapter.(pluginbridge.DraftController)
		if !ok {
			return nil, notImplemented("controlDraft")
		}
		var req pluginbridge.DraftControlRequest
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		raw, err := extensibleParams(params)
		if err != nil {
			return nil, err
		}
		req.Target, req.Metadata = raw["target"], objectMap(raw["metadata"])
		return controller.ControlDraft(ctx, req)
	case "adapter.startDraftWithMessage":
		starter, ok := adapter.(pluginbridge.DraftStarter)
		if !ok {
			return nil, notImplemented("startDraftWithMessage")
		}
		var req pluginbridge.StartDraftWithMessageRequest
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		return starter.StartDraftWithMessage(ctx, req)
	case "adapter.listSessions":
		lister, ok := adapter.(pluginbridge.SessionLister)
		if !ok {
			return nil, notImplemented("listSessions")
		}
		return lister.ListSessions(ctx)
	case "adapter.attachSession":
		attacher, ok := adapter.(pluginbridge.SessionAttacher)
		if !ok {
			return nil, notImplemented("attachSession")
		}
		var req pluginbridge.AttachSessionRequest
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		return attacher.AttachSession(ctx, req)
	case "adapter.readHistory":
		reader, ok := adapter.(pluginbridge.HistoryReader)
		if !ok {
			return nil, notImplemented("readHistory")
		}
		var req struct {
			Session pluginbridge.NativeSession `json:"Session"`
			Limit   int                        `json:"Limit"`
		}
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		return reader.ReadHistory(ctx, req.Session, req.Limit)
	case "adapter.readAgentUsage":
		reader, ok := adapter.(pluginbridge.AgentUsageReader)
		if !ok {
			return nil, notImplemented("readAgentUsage")
		}
		return reader.ReadAgentUsage(ctx)
	case "adapter.readDetail":
		reader, ok := adapter.(pluginbridge.DetailReader)
		if !ok {
			return nil, notImplemented("readDetail")
		}
		var req struct {
			Session pluginbridge.NativeSession `json:"Session"`
		}
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		return reader.ReadDetail(ctx, req.Session)
	case "adapter.cancelHistoryStream":
		var req struct {
			StreamID string `json:"StreamID"`
		}
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		r.closeStream(r.history, req.StreamID)
		return map[string]any{"ok": true}, nil
	case "adapter.resolveApproval":
		resolver, ok := adapter.(pluginbridge.ApprovalResolver)
		if !ok {
			return nil, notImplemented("resolveApproval")
		}
		var req pluginbridge.ApprovalResolutionRequest
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, resolver.ResolveApproval(ctx, req)
	case "adapter.readStatus":
		reader, ok := adapter.(pluginbridge.StatusReader)
		if !ok {
			return nil, notImplemented("readStatus")
		}
		var req struct {
			Session pluginbridge.NativeSession `json:"Session"`
			RunID   string                     `json:"RunID"`
		}
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		return reader.ReadStatus(ctx, req.Session, req.RunID)
	case "adapter.controlSession":
		controller, ok := adapter.(pluginbridge.SessionController)
		if !ok {
			return nil, notImplemented("controlSession")
		}
		var req pluginbridge.ControlSessionRequest
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		raw, err := extensibleParams(params)
		if err != nil {
			return nil, err
		}
		req.Target, req.Metadata = raw["target"], objectMap(raw["metadata"])
		return controller.ControlSession(ctx, req)
	case "adapter.openManagedTerminal":
		launcher, ok := adapter.(pluginbridge.ManagedTerminalLauncher)
		if !ok {
			return nil, notImplemented("openManagedTerminal")
		}
		var req pluginbridge.ManagedTerminalRequest
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		return launcher.OpenManagedTerminal(ctx, req)
	case "adapter.send":
		var req struct {
			Session pluginbridge.NativeSession  `json:"Session"`
			Message pluginbridge.InboundMessage `json:"Message"`
		}
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		return adapter.Send(ctx, req.Session, req.Message)
	case "adapter.unsubscribe":
		var req struct {
			SubscriptionID string `json:"SubscriptionID"`
		}
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		r.closeStream(r.subs, req.SubscriptionID)
		return map[string]any{"ok": true}, nil
	case "adapter.interrupt":
		var req struct {
			Session pluginbridge.NativeSession `json:"Session"`
			TaskID  string                     `json:"TaskID"`
		}
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, adapter.Interrupt(ctx, req.Session, req.TaskID)
	case "adapter.verifyVisibility":
		var req struct {
			Session pluginbridge.NativeSession `json:"Session"`
			Marker  string                     `json:"Marker"`
		}
		if err := DecodeParams(params, &req); err != nil {
			return nil, err
		}
		return adapter.VerifyVisibility(ctx, req.Session, req.Marker)
	default:
		return nil, fmt.Errorf("unknown adapter method %s", method)
	}
}

// waitForRun 处理 adapter.waitForRun：Turn 可能运行数分钟（Hub 对它也不设 RPC 超时），因此不设期限，
// 只在服务端关闭时取消。
func (r *run) waitForRun(params json.RawMessage) (any, error) {
	waiter, ok := r.adapter.(pluginbridge.RunWaiter)
	if !ok {
		return nil, notImplemented("waitForRun")
	}
	var req struct {
		Session pluginbridge.NativeSession `json:"Session"`
		RunID   string                     `json:"RunID"`
	}
	if err := DecodeParams(params, &req); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(r.life)
	defer cancel()
	return waiter.WaitForRun(ctx, req.Session, req.RunID)
}

// notImplemented 返回适配器未实现可选方法时的错误，文本与 SDK 相同。
func notImplemented(name string) error {
	return fmt.Errorf("adapter does not implement %s", name)
}

// extensibleParams 与 SDK 的同名函数一致：controlSession 与 controlDraft 的 target、metadata 是插件自有的
// 不透明扩展，按原始的 snake_case 形状交给适配器。params 缺省时按 null 处理。
func extensibleParams(params json.RawMessage) (map[string]any, error) {
	data := bytes.TrimSpace(params)
	if len(data) == 0 {
		data = []byte("null")
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if err := validateSnakeWire(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// objectMap 与 SDK 一致：metadata 缺省、不是对象或为空时补为空 map，适配器总能拿到非 nil 的 Metadata。
func objectMap(value any) map[string]any {
	raw, ok := value.(map[string]any)
	if !ok || len(raw) == 0 {
		return map[string]any{}
	}
	return raw
}
