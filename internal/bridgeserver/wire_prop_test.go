// Feature: prism-plugin-kiro, Property 2: PluginBridge 线协议 snake_case 往返
// 覆盖：需求 6.3

package bridgeserver

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"testing/quick"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

// wirePropSeed 固定 quick 的随机源：每个用例由一个 int64 种子生成，失败时输出该种子即可原样复现。
const wirePropSeed = 2

func wirePropConfig() *quick.Config {
	return &quick.Config{MaxCount: 200, Rand: rand.New(rand.NewSource(wirePropSeed))}
}

// ---- 生成器 ----

// 字符串候选覆盖需要转义的 HTML 字符、引号、反斜杠、U+2028、中文与表情。
var wireStrings = []string{
	"", "kiro", "会话 A", "<b>&</b>", `带"引号"与\反斜杠`, "行一\n行二", "\u2028分隔", "🚀 emoji",
	"D:\\workspace\\demo", "sess_00000000-0000-4000-8000-000000000001", "x1Y", "ÉcoleID",
}

func wStr(rng *rand.Rand) string {
	if rng.Intn(4) == 0 {
		b := make([]rune, 1+rng.Intn(10))
		for i := range b {
			b[i] = rune(0x20 + rng.Intn(0x2f00)) // 避开代理区与私有区
		}
		return string(b)
	}
	return wireStrings[rng.Intn(len(wireStrings))]
}

// wKey 返回 snake_case 键（动态键在往返中保持原样，因此必须已是 snake_case）。
func wKey(rng *rand.Rand) string {
	keys := []string{"request_id", "source", "agent_mode", "cli_path", "a", "k1", "token_count", "x_y_z"}
	return keys[rng.Intn(len(keys))]
}

func wTime(rng *rand.Rand) time.Time {
	return time.Unix(946684800+rng.Int63n(4_000_000_000), rng.Int63n(1_000_000_000)).UTC()
}

func wStrMap(rng *rand.Rand) map[string]string {
	if rng.Intn(3) == 0 {
		return nil
	}
	m := map[string]string{}
	for i, n := 0, 1+rng.Intn(3); i < n; i++ {
		m[wKey(rng)] = wStr(rng)
	}
	return m
}

// wAny 生成能无损往返的通用 JSON 值：字符串、布尔、数字（float64）、null、非空数组与非空对象。
func wAny(rng *rand.Rand, depth int) any {
	kind := rng.Intn(6)
	if depth <= 0 && kind >= 4 {
		kind = rng.Intn(4)
	}
	switch kind {
	case 0:
		return wStr(rng)
	case 1:
		return rng.Intn(2) == 0
	case 2:
		if rng.Intn(2) == 0 {
			return float64(rng.Int63n(1 << 53))
		}
		return rng.Float64() * 1000
	case 3:
		return nil
	case 4:
		s := make([]any, 1+rng.Intn(3))
		for i := range s {
			s[i] = wAny(rng, depth-1)
		}
		return s
	default:
		return wAnyMap(rng, depth-1, true)
	}
}

func wAnyMap(rng *rand.Rand, depth int, nonNil bool) map[string]any {
	if !nonNil && rng.Intn(3) == 0 {
		return nil
	}
	m := map[string]any{}
	for i, n := 0, 1+rng.Intn(3); i < n; i++ {
		m[wKey(rng)] = wAny(rng, depth)
	}
	return m
}

func wSession(rng *rand.Rand) pluginbridge.NativeSession {
	return pluginbridge.NativeSession{
		PluginID: wStr(rng), NativeSessionID: wStr(rng), NativeThreadID: wStr(rng), Surface: wStr(rng),
		Endpoint: wStr(rng), Cwd: wStr(rng), Visible: rng.Intn(2) == 0,
	}
}

func wMessage(rng *rand.Rand) pluginbridge.InboundMessage {
	m := pluginbridge.InboundMessage{
		PrismMessageID: wStr(rng), Text: wStr(rng), SourceDevice: wStr(rng), Timestamp: wTime(rng), Metadata: wStrMap(rng),
	}
	for i, n := 0, rng.Intn(3); i < n; i++ {
		m.Attachments = append(m.Attachments, pluginbridge.Attachment{Name: wStr(rng), MIMEType: wStr(rng), LocalPath: wStr(rng)})
	}
	return m
}

func wCapability(rng *rand.Rand) pluginbridge.Capability {
	b := func() bool { return rng.Intn(2) == 0 }
	c := pluginbridge.Capability{
		PluginID: wStr(rng), Available: b(), NativeVisibleInput: b(), NativeVisibleOutput: b(), CanAttachSession: b(),
		CanStartSessionWithMessage: b(), CanOpenDraft: b(), CanListSessions: b(), CanReadHistory: b(), CanInterrupt: b(),
		CanApproval: b(), CanForwardSync: b(), CanReverseSync: b(), CanPluginWideWatch: b(), CanWaitRun: b(),
		CanReadStatus: b(), CanControlSession: b(), CanOpenManagedTerminal: b(),
		IntegrationMode: pluginbridge.IntegrationModeProtocolNative, VisibilitySurface: wStr(rng), UnavailableReason: wStr(rng),
	}
	if b() {
		d := &pluginbridge.Diagnostic{
			State: wStr(rng), Code: wStr(rng), Summary: wStr(rng), Detail: wStr(rng), Component: wStr(rng),
			ActualVersion: wStr(rng), RequiredVersion: wStr(rng), Stack: wStr(rng), Metadata: wStrMap(rng),
		}
		if len(d.Metadata) == 0 {
			d.Metadata = nil
		}
		for i, n := 0, rng.Intn(3); i < n; i++ {
			d.Actions = append(d.Actions, wStr(rng))
		}
		if b() {
			d.Facts = wAnyMap(rng, 2, true)
		}
		c.Diagnostics = d
	}
	return c
}

func wEvent(rng *rand.Rand) pluginbridge.PluginEvent {
	return pluginbridge.PluginEvent{
		ID: wStr(rng), Type: wStr(rng), Status: wStr(rng), Summary: wStr(rng),
		Payload: wAnyMap(rng, 3, false), CreatedAt: wTime(rng),
	}
}

func wHint(rng *rand.Rand) pluginbridge.NativeSessionHint {
	return pluginbridge.NativeSessionHint{
		PluginID: wStr(rng), NativeSessionID: wStr(rng), NativeThreadID: wStr(rng), Surface: wStr(rng), Endpoint: wStr(rng),
		Cwd: wStr(rng), Title: wStr(rng), PrismConversationID: wStr(rng), Active: rng.Intn(2) == 0, Visible: rng.Intn(2) == 0,
		LastActivityAt: wTime(rng), Metadata: wStrMap(rng),
	}
}

func wHistoryEvent(rng *rand.Rand) pluginbridge.HistoryStreamEvent {
	e := pluginbridge.HistoryStreamEvent{
		StreamID: wStr(rng), Type: wStr(rng), Source: wStr(rng), Operation: wStr(rng), Error: wStr(rng), Retryable: rng.Intn(2) == 0,
	}
	if rng.Intn(3) != 0 {
		turn := &pluginbridge.HistoryTurn{TurnID: wStr(rng), OrderKey: wStr(rng), Revision: rng.Int63n(1 << 40)}
		for i, n := 0, 1+rng.Intn(3); i < n; i++ {
			m := pluginbridge.HistoryMessage{
				ID: wStr(rng), Role: wStr(rng), Type: wStr(rng), Content: wStr(rng), Status: wStr(rng),
				CreatedAt: wTime(rng), UpdatedAt: wTime(rng), Metadata: wAnyMap(rng, 2, false),
			}
			if rng.Intn(2) == 0 {
				p := &pluginbridge.HistoryProgress{Status: wStr(rng), StartedAt: wTime(rng), CompletedAt: wTime(rng)}
				for j, k := 0, rng.Intn(3); j < k; j++ {
					p.Steps = append(p.Steps, pluginbridge.HistoryProgressStep{
						ID: wStr(rng), Kind: wStr(rng), CallID: wStr(rng), Title: wStr(rng), Detail: wStr(rng), Status: wStr(rng),
					})
				}
				m.Progress = p
			}
			turn.Messages = append(turn.Messages, m)
		}
		e.Turn = turn
	}
	return e
}

// wireSample 是一个待往返的值及其类型的零值指针构造器。
type wireSample struct {
	name  string
	value any
	zero  func() any
}

func wireSamples(rng *rand.Rand) []wireSample {
	return []wireSample{
		{"NativeSession", wSession(rng), func() any { return new(pluginbridge.NativeSession) }},
		{"InboundMessage", wMessage(rng), func() any { return new(pluginbridge.InboundMessage) }},
		{"Capability", wCapability(rng), func() any { return new(pluginbridge.Capability) }},
		{"PluginEvent", wEvent(rng), func() any { return new(pluginbridge.PluginEvent) }},
		{"NativeSessionHint", wHint(rng), func() any { return new(pluginbridge.NativeSessionHint) }},
		{"HistoryStreamEvent", wHistoryEvent(rng), func() any { return new(pluginbridge.HistoryStreamEvent) }},
		{"HistoryStreamRequest", pluginbridge.HistoryStreamRequest{StreamID: wStr(rng), Limit: rng.Intn(50) - 5, Live: rng.Intn(2) == 0}, func() any { return new(pluginbridge.HistoryStreamRequest) }},
		{"SendReceipt", pluginbridge.SendReceipt{
			NativeMessageID: wStr(rng), CanonicalNativeSessionID: wStr(rng), CanonicalNativeThreadID: wStr(rng),
			Accepted: rng.Intn(2) == 0, Visible: rng.Intn(2) == 0, PendingConfirmation: rng.Intn(2) == 0, QueuePending: rng.Intn(2) == 0, Detail: wStr(rng),
		}, func() any { return new(pluginbridge.SendReceipt) }},
		{"VisibilityResult", pluginbridge.VisibilityResult{
			Visible: rng.Intn(2) == 0, Marker: wStr(rng), Evidence: wStr(rng), CheckedAt: wTime(rng), FailureReason: wStr(rng),
		}, func() any { return new(pluginbridge.VisibilityResult) }},
		{"AttachSessionRequest", pluginbridge.AttachSessionRequest{
			PrismConversationID: wStr(rng), PluginID: wStr(rng), NativeSessionID: wStr(rng), NativeThreadID: wStr(rng),
			Cwd: wStr(rng), SourceDevice: wStr(rng), Metadata: wStrMap(rng),
		}, func() any { return new(pluginbridge.AttachSessionRequest) }},
		{"DraftOpenRequest", pluginbridge.DraftOpenRequest{
			DraftID: wStr(rng), PluginID: wStr(rng), Cwd: wStr(rng), SourceDevice: wStr(rng), Metadata: wStrMap(rng),
		}, func() any { return new(pluginbridge.DraftOpenRequest) }},
		{"DraftOpenResult", pluginbridge.DraftOpenResult{
			DraftID: wStr(rng), Cwd: wStr(rng), Controls: wAnyMap(rng, 3, false), DraftFingerprint: wStr(rng),
		}, func() any { return new(pluginbridge.DraftOpenResult) }},
		{"ApprovalResolutionRequest", pluginbridge.ApprovalResolutionRequest{
			PrismConversationID: wStr(rng), PluginID: wStr(rng), Session: wSession(rng), ApprovalRequestID: wStr(rng),
			ActionID: wStr(rng), Input: wStr(rng), SourceDevice: wStr(rng), Metadata: wStrMap(rng),
		}, func() any { return new(pluginbridge.ApprovalResolutionRequest) }},
	}
}

func sampleNamed(rng *rand.Rand, name string) any {
	for _, s := range wireSamples(rng) {
		if s.name == name {
			return s.value
		}
	}
	panic("未知样本：" + name)
}

// ---- 属性 ----

// 对任意请求参数或响应载荷结构体：MarshalWire 写出的字段名全是 snake_case，UnmarshalWire 解码后与原值等价。
func TestPropWireSnakeCaseRoundTrip(t *testing.T) {
	prop := func(seed int64) bool {
		for _, s := range wireSamples(rand.New(rand.NewSource(seed))) {
			data, err := MarshalWire(s.value)
			if err != nil {
				t.Logf("种子 %d：%s 编码失败：%v", seed, s.name, err)
				return false
			}
			var generic any
			if err := json.Unmarshal(data, &generic); err != nil {
				t.Logf("种子 %d：%s 输出不是合法 JSON：%v", seed, s.name, err)
				return false
			}
			if err := validateSnakeWire(generic); err != nil {
				t.Logf("种子 %d：%s 含非 snake_case 字段：%v\n%s", seed, s.name, err, data)
				return false
			}
			out := s.zero()
			if err := UnmarshalWire(data, out); err != nil {
				t.Logf("种子 %d：%s 解码失败：%v\n%s", seed, s.name, err, data)
				return false
			}
			if got := reflect.ValueOf(out).Elem().Interface(); !reflect.DeepEqual(got, s.value) {
				t.Logf("种子 %d：%s 往返后不等价\n原值：%#v\n往返：%#v\n线上：%s", seed, s.name, s.value, got, data)
				return false
			}
		}
		return true
	}
	if err := quick.Check(prop, wirePropConfig()); err != nil {
		t.Fatal(err)
	}
}

// 对任意响应载荷：本包 EncodeResponse 的整行与 SDK StdioServer 写出的行逐字节一致，且载荷可解码回原值。
func TestPropWireResponsesMatchSDK(t *testing.T) {
	adapter := &goldenAdapter{}
	sdk := startSDKHarness(t, adapter)
	var n int
	call := func(method string, result any) []byte {
		n++
		id := fmt.Sprintf("prop-%d", n)
		adapter.set(result, nil)
		line := sdk.call(t, fmt.Sprintf(`{"id":%q,"method":%q,"params":{}}`, id, method))
		if want := ourResponse(id, result, nil); string(line) != string(want) {
			assertSameLine(t, line, want)
		}
		return line
	}
	prop := func(seed int64) bool {
		rng := rand.New(rand.NewSource(seed))
		call("adapter.probe", wCapability(rng))
		call("adapter.send", pluginbridge.SendReceipt{NativeMessageID: wStr(rng), Accepted: true, Detail: wStr(rng)})
		call("adapter.verifyVisibility", pluginbridge.VisibilityResult{Visible: true, Marker: wStr(rng), CheckedAt: wTime(rng)})
		call("adapter.waitForRun", wEvent(rng))
		hints := make([]pluginbridge.NativeSessionHint, 1+rng.Intn(3))
		for i := range hints {
			hints[i] = wHint(rng)
		}
		line := call("adapter.listSessions", hints)
		var resp struct {
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Logf("种子 %d：响应行无法解析：%v", seed, err)
			return false
		}
		var back []pluginbridge.NativeSessionHint
		if err := UnmarshalWire(resp.Payload, &back); err != nil || !reflect.DeepEqual(back, hints) {
			t.Logf("种子 %d：listSessions 载荷往返不等价：%v", seed, err)
			return false
		}
		return true
	}
	cfg := wirePropConfig()
	cfg.MaxCount = 100
	if err := quick.Check(prop, cfg); err != nil {
		t.Fatal(err)
	}
}

// 对任意请求参数：本包按 snake_case 编码的参数，SDK 与 DecodeParams 都解码为与原值等价的结构体。
func TestPropWireRequestsDecodeLikeSDK(t *testing.T) {
	adapter := &goldenAdapter{}
	sdk := startSDKHarness(t, adapter)
	var n int
	// invoke 发送一条 method 请求，返回 SDK 交给适配器的参数，以及本包 DecodeRequest 取得的 params。
	invoke := func(method string, params any, result any) ([]any, json.RawMessage) {
		n++
		id := fmt.Sprintf("req-%d", n)
		raw, err := MarshalWire(params)
		if err != nil {
			t.Fatalf("编码参数失败：%v", err)
		}
		adapter.set(result, nil)
		line := sdk.call(t, fmt.Sprintf(`{"id":%q,"method":%q,"params":%s}`, id, method, raw))
		var resp struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(line, &resp); err != nil || !resp.OK {
			t.Fatalf("SDK 没有返回成功响应：%s", line)
		}
		calls, args := adapter.received()
		if calls != 1 {
			t.Fatalf("SDK 调用适配器 %d 次，应为 1 次", calls)
		}
		req, err := DecodeRequest([]byte(fmt.Sprintf(`{"id":%q,"method":%q,"params":%s}`, id, method, raw)))
		if err != nil {
			t.Fatalf("DecodeRequest 失败：%v", err)
		}
		return args, req.Params
	}
	prop := func(seed int64) bool {
		rng := rand.New(rand.NewSource(seed))
		session, msg := wSession(rng), wMessage(rng)
		args, params := invoke("adapter.send", map[string]any{"session": session, "message": msg}, pluginbridge.SendReceipt{Accepted: true})
		var send sdkSendParams
		if err := DecodeParams(params, &send); err != nil || !reflect.DeepEqual(args, []any{session, msg}) || !reflect.DeepEqual([]any{send.Session, send.Message}, args) {
			t.Logf("种子 %d：send 参数不一致 err=%v\nSDK ：%#v\n本包：%#v\n原值：%#v %#v", seed, err, args, send, session, msg)
			return false
		}

		attach := sampleNamed(rng, "AttachSessionRequest").(pluginbridge.AttachSessionRequest)
		args, params = invoke("adapter.attachSession", attach, pluginbridge.NativeSession{})
		var gotAttach pluginbridge.AttachSessionRequest
		if err := DecodeParams(params, &gotAttach); err != nil || !reflect.DeepEqual(args, []any{attach}) || !reflect.DeepEqual(gotAttach, attach) {
			t.Logf("种子 %d：attachSession 参数不一致 err=%v\nSDK ：%#v\n本包：%#v", seed, err, args, gotAttach)
			return false
		}

		resolve := sampleNamed(rng, "ApprovalResolutionRequest").(pluginbridge.ApprovalResolutionRequest)
		args, params = invoke("adapter.resolveApproval", resolve, nil)
		var gotResolve pluginbridge.ApprovalResolutionRequest
		if err := DecodeParams(params, &gotResolve); err != nil || !reflect.DeepEqual(args, []any{resolve}) || !reflect.DeepEqual(gotResolve, resolve) {
			t.Logf("种子 %d：resolveApproval 参数不一致 err=%v\nSDK ：%#v\n本包：%#v", seed, err, args, gotResolve)
			return false
		}
		return true
	}
	cfg := wirePropConfig()
	cfg.MaxCount = 100
	if err := quick.Check(prop, cfg); err != nil {
		t.Fatal(err)
	}
}
