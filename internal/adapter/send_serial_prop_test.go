package adapter

// Feature: prism-plugin-kiro, Property 23: 同会话至多一个 Active_Turn（串行化）
// 覆盖：需求 10.9
//
// 对同一会话并发发起随机数量（1–6）的 send，三种形态：
//   - 先到者在加载期间持有发送锁（Fake 延迟 session/load），其余的 send 之后才到：先到的受理，其余都返回 session_busy；
//   - 全部同时发起，Turn 停在闸门处：恰好一个被受理，其余返回 session_busy；
//   - 全部同时发起，Turn 很快结束：每个 send 要么被受理要么 session_busy。
// 任何形态下，Fake 记录的 session/prompt 数等于被受理的 send 数，被受理的 prompt 文本就是对应 send 的文本，并且前一个 prompt
// 的响应早于后一个 prompt 的请求（任一时刻该会话至多一个 Active_Turn）；闸门形态下只加载一次、只发一个 prompt。

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	propBSerialOrdered = iota // 先到者加载期间持锁，其余之后到达，Turn 停在闸门
	propBSerialGated          // 同时发起，Turn 停在闸门
	propBSerialQuick          // 同时发起，Turn 很快结束
	propBSerialModes
)

type propBSerialCase struct {
	Mode  int
	Sends int // 并发的 send 数（1–6）
}

func propBGenSerial(r *rand.Rand) propBSerialCase {
	return propBSerialCase{Mode: r.Intn(propBSerialModes), Sends: 1 + r.Intn(6)}
}

type propBSerialResult struct {
	index   int
	receipt pluginbridge.SendReceipt
	err     error
}

func TestPropertyBConcurrentSendsAreSerialized(t *testing.T) {
	propBCheck(t, 2301, propBGenSerial, func(t *testing.T, c propBSerialCase) error {
		const id, gate = "sess_pb23", "pb23-gate"
		sc := harnessSessionScenario(id)
		if c.Mode != propBSerialQuick {
			sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{{Type: fakeacp.StepGate, Name: gate}}}
		}
		if c.Mode == propBSerialOrdered {
			sc.Faults = []fakeacp.Fault{{Method: kiro.MethodSessionLoad, SessionID: id, Times: 1, DelayMs: 25}}
		}
		h := harnessNew(t, sc)

		results := make(chan propBSerialResult, c.Sends)
		send := func(i int) {
			go func() {
				receipt, err := h.a.Send(h.reqCtx(), h.native(id), harnessMessage(fmt.Sprintf("消息-%d", i)))
				results <- propBSerialResult{i, receipt, err}
			}()
		}
		send(0)
		if c.Mode == propBSerialOrdered {
			h.waitLog("先到的 send 加载会话", func(l *fakeacp.Log) bool { return l.Count(kiro.MethodSessionLoad) == 1 })
		}
		for i := 1; i < c.Sends; i++ {
			send(i)
		}
		got := make([]propBSerialResult, c.Sends)
		for range c.Sends {
			select {
			case r := <-results:
				got[r.index] = r
			case <-time.After(harnessTimeout):
				return errors.New("等待并发的 send 返回超时")
			}
		}

		var accepted []propBSerialResult
		for _, r := range got {
			switch {
			case r.err == nil && r.receipt.Accepted:
				accepted = append(accepted, r)
			case bridgeserver.CodeOf(r.err) == bridgeserver.CodeSessionBusy:
			default:
				return fmt.Errorf("第 %d 个 send 应被受理或返回 session_busy，实际为 %+v、%v", r.index, r.receipt, r.err)
			}
		}
		if len(accepted) == 0 {
			return errors.New("至少应有一个 send 被受理")
		}
		if c.Mode != propBSerialQuick {
			if len(accepted) != 1 {
				return fmt.Errorf("Turn 停在闸门处时恰好一个 send 被受理，实际 %d 个", len(accepted))
			}
			if c.Mode == propBSerialOrdered && accepted[0].index != 0 {
				return fmt.Errorf("先到的 send 持有发送锁，应由它被受理，实际被受理的是第 %d 个", accepted[0].index)
			}
			log := h.log()
			if log.Count(kiro.MethodSessionLoad) != 1 || log.Count(kiro.MethodSessionPrompt) != 1 {
				return fmt.Errorf("应只加载一次、只发一个 prompt，实际 session/load %d 次、session/prompt %d 次",
					log.Count(kiro.MethodSessionLoad), log.Count(kiro.MethodSessionPrompt))
			}
			h.world.OpenGate(gate)
		}
		for _, r := range accepted {
			if turn, ok := h.sm.Turn(r.receipt.NativeMessageID); ok {
				h.waitTurn(turn)
			}
		}
		h.waitReleased(id)

		// 被受理的 send 与 prompt 一一对应；前一个 prompt 的响应早于后一个 prompt 的请求。
		log := h.log()
		prompts := log.Calls(kiro.MethodSessionPrompt)
		if len(prompts) != len(accepted) {
			return fmt.Errorf("session/prompt 应有 %d 次（被受理的 send 数），实际 %d 次", len(accepted), len(prompts))
		}
		for i, p := range prompts {
			var params struct {
				Prompt []kiro.ContentBlock `json:"prompt"`
			}
			if err := json.Unmarshal(p.Params, &params); err != nil || len(params.Prompt) != 1 {
				return fmt.Errorf("无法解析第 %d 个 prompt：%s", i+1, p.Params)
			}
			if i > 0 {
				resp, ok := log.ResponseTo(prompts[i-1])
				if !ok || resp.Seq > p.Seq {
					return fmt.Errorf("第 %d 个 prompt 发出时，前一个 prompt 还没有响应（同一会话出现了两个 Active_Turn）", i+1)
				}
			}
		}
		want := map[string]bool{}
		for _, r := range accepted {
			want[fmt.Sprintf("消息-%d", r.index)] = true
		}
		for _, p := range prompts {
			var params struct {
				Prompt []kiro.ContentBlock `json:"prompt"`
			}
			_ = json.Unmarshal(p.Params, &params)
			if !want[params.Prompt[0].Text] {
				return fmt.Errorf("prompt 文本 %q 不属于任何被受理的 send", params.Prompt[0].Text)
			}
			delete(want, params.Prompt[0].Text)
		}
		return nil
	})
}
