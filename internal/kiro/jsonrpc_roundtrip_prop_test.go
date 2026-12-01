// Feature: prism-plugin-kiro, Property 1: JSON-RPC 帧往返
// 覆盖：需求 5.1、5.9

package kiro

import (
	"bytes"
	"context"
	"encoding/json"
	"math/rand"
	"reflect"
	"testing"
	"testing/quick"
	"time"
)

// ---- 本文件的生成器也供 jsonrpc_badline_prop_test.go 与 jsonrpc_unknown_prop_test.go 使用 ----

// 字符串候选覆盖需要转义的字符：换行、引号、反斜杠、HTML 字符、U+2028、中文与表情。
var rpcPropStrings = []string{
	"", "x", "会话 A", "line1\nline2", "tab\there", `带"引号"与\反斜杠`, "<b>&</b>", "\u2028\u2029", "🚀 emoji",
	"D:\\workspace\\demo", "/home/user/a b", "sess_00000000-0000-4000-8000-000000000001", "\x00\x1f控制字符",
}

func rpcPropString(rng *rand.Rand) string {
	if rng.Intn(4) == 0 {
		b := make([]rune, rng.Intn(12))
		for i := range b {
			b[i] = rune(0x20 + rng.Intn(0x2f00)) // 避开代理区
		}
		return string(b)
	}
	return rpcPropStrings[rng.Intn(len(rpcPropStrings))]
}

// rpcPropValue 生成任意 JSON 值：字符串、布尔、数字、null、数组与对象（键也是任意字符串）。数字取能在 float64 中无损往返的值。
func rpcPropValue(rng *rand.Rand, depth int) any {
	kind := rng.Intn(7)
	if depth <= 0 && kind >= 5 {
		kind = rng.Intn(5)
	}
	switch kind {
	case 0:
		return rpcPropString(rng)
	case 1:
		return rng.Intn(2) == 0
	case 2:
		if rng.Intn(2) == 0 {
			return float64(rng.Int63n(1<<53) - 1<<52)
		}
		return rng.NormFloat64() * 1e6
	case 3, 4:
		return nil
	case 5:
		s := make([]any, rng.Intn(4))
		for i := range s {
			s[i] = rpcPropValue(rng, depth-1)
		}
		return s
	default:
		return rpcPropObject(rng, depth-1)
	}
}

func rpcPropObject(rng *rand.Rand, depth int) map[string]any {
	m := map[string]any{}
	for i, n := 0, rng.Intn(5); i < n; i++ {
		m[rpcPropString(rng)] = rpcPropValue(rng, depth)
	}
	return m
}

// rpcPropID 返回请求 id 的 JSON 原文：整数或字符串。
func rpcPropID(rng *rand.Rand) json.RawMessage {
	if rng.Intn(2) == 0 {
		b, _ := json.Marshal(rng.Int63n(1 << 40))
		return b
	}
	b, _ := json.Marshal(rpcPropString(rng) + "-id")
	return b
}

func rpcPropConfig(seed int64) *quick.Config {
	return &quick.Config{MaxCount: 150, Rand: rand.New(rand.NewSource(seed))}
}

// rpcPropDecode 把一段 JSON 解码为通用值。
func rpcPropDecode(t *testing.T, data []byte) (any, bool) {
	t.Helper()
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Logf("不是合法 JSON：%v（%.200q）", err, data)
		return nil, false
	}
	return v, true
}

// rpcPropNextLine 返回 Conn 写出的下一行原文（含结尾换行）。
func (p *rpcTestPeer) rpcPropNextLine() []byte {
	p.t.Helper()
	select {
	case line, ok := <-p.out:
		if !ok {
			p.t.Fatal("Conn 的输出通道已关闭")
		}
		return line
	case <-time.After(rpcTestTimeout):
		p.t.Fatal("等待 Conn 写出超时")
		return nil
	}
}

// rpcPropFrame 是 Conn 写出的一帧：检查它恰好是一行紧凑 JSON，并返回解码后的字段。
type rpcPropFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

func rpcPropParseFrame(t *testing.T, line []byte) (rpcPropFrame, bool) {
	t.Helper()
	if len(line) == 0 || line[len(line)-1] != '\n' || bytes.Count(line, []byte("\n")) != 1 {
		t.Logf("帧不是恰好一行：%.200q", line)
		return rpcPropFrame{}, false
	}
	var f rpcPropFrame
	if err := json.Unmarshal(line, &f); err != nil {
		t.Logf("帧不是合法 JSON：%v（%.200q）", err, line)
		return rpcPropFrame{}, false
	}
	if f.JSONRPC != "2.0" {
		t.Logf("帧的 jsonrpc 应为 2.0：%.200q", line)
		return rpcPropFrame{}, false
	}
	return f, true
}

// 对任意请求、响应、通知与错误：Conn 写出的每一帧是恰好一行的合法 JSON-RPC 2.0 消息，解析回来与原消息等价；
// Conn 读入的同类消息也解析为等价的内容（请求 id 原文保留）。
func TestPropJSONRPCFrameRoundTrip(t *testing.T) {
	p := rpcTestDial(t, ConnOptions{})
	notes := p.rpcTestCollectNotify("prop/notify")
	requests := make(chan *InboundRequest, 4)
	p.conn.HandleRequest("prop/request", func(req *InboundRequest) { requests <- req })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	prop := func(seed int64) bool {
		rng := rand.New(rand.NewSource(seed))

		// A. 出站请求：写出的帧与参数等价；Kiro 以同一参数作为结果回复，Call 读回等价的结果。
		params := rpcPropObject(rng, 3)
		pc, err := p.conn.Go(ctx, "prop/call", params)
		if err != nil {
			t.Logf("种子 %d：Go 失败：%v", seed, err)
			return false
		}
		f, ok := rpcPropParseFrame(t, p.rpcPropNextLine())
		if !ok || f.Method != "prop/call" || len(f.ID) == 0 {
			t.Logf("种子 %d：请求帧不正确：%+v", seed, f)
			return false
		}
		if got, ok := rpcPropDecode(t, f.Params); !ok || !reflect.DeepEqual(got, any(params)) {
			t.Logf("种子 %d：请求参数往返后不等价\n原值：%#v\n往返：%#v", seed, params, got)
			return false
		}
		p.reply(f.ID, params)
		res, err := pc.Wait(ctx)
		if got, ok := rpcPropDecode(t, res); err != nil || !ok || !reflect.DeepEqual(got, any(params)) {
			t.Logf("种子 %d：响应结果往返后不等价（err=%v）：%#v", seed, err, got)
			return false
		}

		// B. 出站通知：没有 id，参数等价。
		note := rpcPropObject(rng, 3)
		if err := p.conn.Notify(ctx, "prop/note", note); err != nil {
			t.Logf("种子 %d：Notify 失败：%v", seed, err)
			return false
		}
		f, ok = rpcPropParseFrame(t, p.rpcPropNextLine())
		if !ok || f.Method != "prop/note" || len(f.ID) != 0 {
			t.Logf("种子 %d：通知帧不正确：%+v", seed, f)
			return false
		}
		if got, ok := rpcPropDecode(t, f.Params); !ok || !reflect.DeepEqual(got, any(note)) {
			t.Logf("种子 %d：通知参数往返后不等价", seed)
			return false
		}

		// C. 入站通知：处理器收到的参数与发出的等价。
		inNote := rpcPropObject(rng, 3)
		p.feedJSON(map[string]any{"jsonrpc": "2.0", "method": "prop/notify", "params": inNote})
		select {
		case n := <-notes:
			if got, ok := rpcPropDecode(t, n.Params); !ok || n.Method != "prop/notify" || !reflect.DeepEqual(got, any(inNote)) {
				t.Logf("种子 %d：入站通知往返后不等价", seed)
				return false
			}
		case <-time.After(rpcTestTimeout):
			t.Logf("种子 %d：入站通知没有被分发", seed)
			return false
		}

		// D. 入站请求：id 原文与参数保留，回复帧带同一 id 与等价的结果。
		inID, inParams := rpcPropID(rng), rpcPropObject(rng, 3)
		p.feedJSON(map[string]any{"jsonrpc": "2.0", "id": inID, "method": "prop/request", "params": inParams})
		var req *InboundRequest
		select {
		case req = <-requests:
		case <-time.After(rpcTestTimeout):
			t.Logf("种子 %d：入站请求没有被分发", seed)
			return false
		}
		if got, ok := rpcPropDecode(t, req.Params); !ok || !bytes.Equal(req.ID, inID) || !reflect.DeepEqual(got, any(inParams)) {
			t.Logf("种子 %d：入站请求往返后不等价（id %s → %s）", seed, inID, req.ID)
			return false
		}
		result := rpcPropObject(rng, 3)
		if err := req.Reply(ctx, result); err != nil {
			t.Logf("种子 %d：Reply 失败：%v", seed, err)
			return false
		}
		f, ok = rpcPropParseFrame(t, p.rpcPropNextLine())
		if !ok || !bytes.Equal(f.ID, inID) {
			t.Logf("种子 %d：回复帧的 id 应为 %s：%+v", seed, inID, f)
			return false
		}
		if got, ok := rpcPropDecode(t, f.Result); !ok || !reflect.DeepEqual(got, any(result)) {
			t.Logf("种子 %d：回复结果往返后不等价", seed)
			return false
		}

		// E. 错误响应：code、message 与 data 原样保留。
		pc, err = p.conn.Go(ctx, "prop/fail", nil)
		if err != nil {
			t.Logf("种子 %d：Go 失败：%v", seed, err)
			return false
		}
		f, ok = rpcPropParseFrame(t, p.rpcPropNextLine())
		if !ok {
			return false
		}
		data, code, msg := rpcPropObject(rng, 2), -32000+rng.Intn(5), rpcPropString(rng)
		p.replyError(f.ID, map[string]any{"code": code, "message": msg, "data": data})
		_, err = pc.Wait(ctx)
		acp, isACP := err.(*ACPError)
		if !isACP {
			t.Logf("种子 %d：应返回 *ACPError：%v", seed, err)
			return false
		}
		if got, ok := rpcPropDecode(t, acp.Data); !ok || acp.Code != code || acp.Message != msg || !reflect.DeepEqual(got, any(data)) {
			t.Logf("种子 %d：错误对象往返后不等价：%+v", seed, acp)
			return false
		}
		return true
	}
	if err := quick.Check(prop, rpcPropConfig(1)); err != nil {
		t.Fatal(err)
	}
}
