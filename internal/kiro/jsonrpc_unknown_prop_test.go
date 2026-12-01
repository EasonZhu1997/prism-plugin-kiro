// Feature: prism-plugin-kiro, Property 4: 未知输入容错
// 覆盖：需求 5.4、5.5

package kiro

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"testing"
	"testing/quick"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

// unknownPropProvider 把一条现成的 Conn 包装成 ConnProvider，使真实的 ACPClient 直接读写它。
type unknownPropProvider struct{ conn *Conn }

func (p unknownPropProvider) Conn(context.Context) (*Conn, InitializeResult, error) {
	return p.conn, InitializeResult{ProtocolVersion: 1}, nil
}

func (p unknownPropProvider) Current() (*Conn, InitializeResult, bool) {
	return p.conn, InitializeResult{ProtocolVersion: 1}, true
}

func (unknownPropProvider) Diagnostic() pluginbridge.Diagnostic { return pluginbridge.Diagnostic{} }

// rpcPropUnknownFields 返回若干未知字段（任意键、任意 JSON 值）。
func rpcPropUnknownFields(rng *rand.Rand) map[string]any {
	m := map[string]any{}
	for i, n := 0, 1+rng.Intn(3); i < n; i++ {
		m[fmt.Sprintf("unknown%d_%s", i, rpcPropString(rng))] = rpcPropValue(rng, 2)
	}
	return m
}

func rpcPropMerge(dst map[string]any, extra map[string]any) map[string]any {
	for k, v := range extra {
		dst[k] = v
	}
	return dst
}

// 对任意未知 ACP 通知、未知 sessionUpdate 类型与携带未知字段的消息：Conn 与 ACPClient 忽略未知部分，后续消息照常处理；
// 对任意未实现的入站请求方法：回以 -32601 并带回原 id，连接保持打开。
func TestPropJSONRPCUnknownInputTolerated(t *testing.T) {
	p := rpcTestDial(t, ConnOptions{})
	client := NewACPClient(unknownPropProvider{conn: p.conn}, ClientOptions{})
	type seen struct {
		sessionID string
		update    SessionUpdate
	}
	updates := make(chan seen, 1024)
	client.OnSessionUpdate(func(sessionID string, u SessionUpdate) { updates <- seen{sessionID, u} })
	approvals := make(chan ApprovalRequest, 16)
	client.OnPermissionRequest(func(req ApprovalRequest) { approvals <- req })
	if _, err := client.EnsureStarted(context.Background()); err != nil { // 注册处理器
		t.Fatalf("EnsureStarted 失败：%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	prop := func(seed int64) bool {
		rng := rand.New(rand.NewSource(seed))
		const sid = "sess_prop-unknown"
		var wantText []string             // 按到达顺序应收到的已知更新的文本
		wantNotFound := map[string]bool{} // 应收到 -32601 回复的入站请求 id（JSON 原文）
		approvalCount := 0

		for i, n := 0, 3+rng.Intn(20); i < n; i++ {
			switch rng.Intn(5) {
			case 0: // 未知通知方法，参数是任意 JSON（对象、数组、标量或缺省）
				msg := map[string]any{"jsonrpc": "2.0", "method": fmt.Sprintf("_kiro/prop/unknown_%d_%d", seed%1000, i)}
				if rng.Intn(4) != 0 {
					msg["params"] = rpcPropValue(rng, 3)
				}
				p.feedJSON(msg)
			case 1: // 未知的 sessionUpdate 类型，带任意字段
				update := rpcPropMerge(map[string]any{"sessionUpdate": fmt.Sprintf("prop_unknown_type_%d", rng.Intn(1000))}, rpcPropUnknownFields(rng))
				p.feedJSON(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": sid, "update": update}})
			case 2: // 已知类型但携带未知字段（update、content、_meta 与 params 层）
				text := fmt.Sprintf("片段%d-%s", i, rpcPropString(rng))
				content := rpcPropMerge(map[string]any{"type": "text", "text": text}, rpcPropUnknownFields(rng))
				update := rpcPropMerge(map[string]any{
					"sessionUpdate": "agent_message_chunk", "content": content,
					"_meta": rpcPropMerge(map[string]any{"kiro": rpcPropMerge(map[string]any{"messageId": fmt.Sprintf("m-%d", i)}, rpcPropUnknownFields(rng))}, rpcPropUnknownFields(rng)),
				}, rpcPropUnknownFields(rng))
				p.feedJSON(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": rpcPropMerge(map[string]any{"sessionId": sid, "update": update}, rpcPropUnknownFields(rng))})
				wantText = append(wantText, text)
			case 3: // 未实现的入站请求方法
				id := rpcPropID(rng)
				for wantNotFound[string(id)] {
					id = rpcPropID(rng)
				}
				wantNotFound[string(id)] = true
				p.feedJSON(map[string]any{"jsonrpc": "2.0", "id": id, "method": fmt.Sprintf("prop/unimplemented_%d", rng.Intn(1000)), "params": rpcPropValue(rng, 2)})
			default: // 已知的审批请求，携带未知字段
				req := rpcPropMerge(map[string]any{
					"sessionId": sid,
					"toolCall":  rpcPropMerge(map[string]any{"toolCallId": "tc-1", "title": "运行命令"}, rpcPropUnknownFields(rng)),
					"options":   []any{rpcPropMerge(map[string]any{"optionId": "allow_once", "name": "允许一次", "kind": "allow_once"}, rpcPropUnknownFields(rng))},
				}, rpcPropUnknownFields(rng))
				p.feedJSON(map[string]any{"jsonrpc": "2.0", "id": rpcPropID(rng), "method": "session/request_permission", "params": req})
				approvalCount++
			}
		}

		// 已知更新按到达顺序全部送达，文本不受未知字段影响；未知类型的更新不会混入已知更新之间的顺序。
		for _, want := range wantText {
			for {
				select {
				case got := <-updates:
					if got.update.SessionUpdate != UpdateAgentMessageChunk {
						continue // 未知类型的更新：不关心是否交付，只要不影响后续
					}
					if got.sessionID != sid || got.update.Content == nil || got.update.Content.Text != want {
						t.Logf("种子 %d：期望文本 %q，收到 %+v", seed, want, got)
						return false
					}
				case <-time.After(rpcTestTimeout):
					t.Logf("种子 %d：已知更新 %q 没有送达", seed, want)
					return false
				}
				break
			}
		}
		// 每个未实现的请求都收到 -32601，id 原样带回。
		for range len(wantNotFound) {
			f, ok := rpcPropParseFrame(t, p.rpcPropNextLine())
			if !ok {
				return false
			}
			var e struct {
				Code int `json:"code"`
			}
			if !wantNotFound[string(f.ID)] || json.Unmarshal(f.Error, &e) != nil || e.Code != CodeMethodNotFound {
				t.Logf("种子 %d：应为带原 id 的 -32601 回复：%+v", seed, f)
				return false
			}
			delete(wantNotFound, string(f.ID))
		}
		// 审批请求照常送达；以取消回复，避免待回复项累积。
		for range approvalCount {
			select {
			case req := <-approvals:
				if len(req.Options) != 1 || req.Options[0].OptionID != "allow_once" {
					t.Logf("种子 %d：审批选项被未知字段破坏：%+v", seed, req)
					return false
				}
				if err := client.RespondPermission(ctx, req.RequestID, CancelledOutcome()); err != nil {
					t.Logf("种子 %d：回复审批失败：%v", seed, err)
					return false
				}
				if _, ok := rpcPropParseFrame(t, p.rpcPropNextLine()); !ok {
					return false
				}
			case <-time.After(rpcTestTimeout):
				t.Logf("种子 %d：审批请求没有送达", seed)
				return false
			}
		}
		if err := p.conn.Err(); err != nil {
			t.Logf("种子 %d：未知输入不应关闭连接：%v", seed, err)
			return false
		}
		return true
	}
	if err := quick.Check(prop, rpcPropConfig(4)); err != nil {
		t.Fatal(err)
	}
}
