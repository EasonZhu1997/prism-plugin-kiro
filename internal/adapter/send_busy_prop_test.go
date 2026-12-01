package adapter

// Feature: prism-plugin-kiro, Property 22: 忙会话发送分支
// 覆盖：需求 10.7、10.8
//
// 会话已有 Active_Turn 时随机决定 Extension_Method_List 是否含 _session/steer，并随机决定消息是否带图片：
//   - 公布 _session/steer 且消息只有文字：经 steer 投递，返回 Accepted 与 QueuePending 为 true、NativeMessageID 为当前 Turn 的
//     Run_ID 的回执，Fake 收到一次 _session/steer（文本原样），没有 session/load 与 session/prompt。
//   - 未公布 _session/steer：返回 code 为 session_busy 的错误，不发 steer、prompt，也不加载会话。Kiro CLI 3.7.0 不公布 steer，
//     忙会话的 send 因此一律返回 session_busy（设计 D10）。
//   - 与任务文字的差异：steer 只能携带文本，所以公布 steer 但消息带图片时同样返回 session_busy（send.go 的 sendSteer）。
//
// 两种情况下进行中的 Turn 都不受影响。

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const propBBusyGate = "pb22-gate"

type propBBusyCase struct {
	Steer  bool   // Extension_Method_List 是否含 _session/steer
	Images bool   // 消息是否带图片
	Text   string // 消息文本（含非空白字符）
}

func propBGenBusy(r *rand.Rand) propBBusyCase {
	return propBBusyCase{
		Steer:  r.Intn(2) == 0,
		Images: r.Intn(3) == 0,
		Text:   "请" + propBText(r, []rune("甲乙丙 abc,.!\n"), 0, 20),
	}
}

func TestPropertyBBusySessionSendBranches(t *testing.T) {
	data, err := base64.StdEncoding.DecodeString(propBPNGBase64)
	if err != nil {
		t.Fatal(err)
	}
	png := filepath.Join(t.TempDir(), "photo.png")
	if err := os.WriteFile(png, data, 0o600); err != nil {
		t.Fatal(err)
	}

	propBCheck(t, 2201, propBGenBusy, func(t *testing.T, c propBBusyCase) error {
		const id = "sess_pb22"
		sc := harnessSessionScenario(id)
		sc.Initialize.Steer = c.Steer
		sc.Prompt.Default = &fakeacp.TurnSpec{Steps: []fakeacp.Step{{Type: fakeacp.StepGate, Name: propBBusyGate}}}
		h := harnessNew(t, sc)
		turn := h.prompt(id, "长任务")

		var atts []pluginbridge.Attachment
		if c.Images {
			atts = append(atts, pluginbridge.Attachment{Name: "photo.png", MIMEType: "image/png", LocalPath: png})
		}
		mark := h.mark()
		receipt, err := h.a.Send(h.reqCtx(), h.native(id), harnessMessage(c.Text, atts...))

		var methods []string
		var steerParams json.RawMessage
		for _, r := range h.requestsSince(mark) {
			if r.Method == kiro.MethodSessionList {
				continue // 会话记录不在缓存中时 send 先读一次会话列表，不加载会话
			}
			methods = append(methods, r.Method)
			if r.Method == kiro.MethodSessionSteer {
				steerParams = r.Params
			}
		}
		if active, ok := h.sm.ActiveTurn(id); !ok || active != turn {
			return errors.New("进行中的 Turn 不应受影响")
		}

		if c.Steer && !c.Images {
			if err != nil {
				return fmt.Errorf("公布 _session/steer 时忙会话的 send 应成功，实际为 %v", err)
			}
			if !receipt.Accepted || !receipt.QueuePending || receipt.NativeMessageID != turn.RunID() || receipt.CanonicalNativeSessionID != id {
				return fmt.Errorf("应返回 Accepted 与 QueuePending 为 true、属于当前 Turn 的回执，实际为 %+v", receipt)
			}
			if len(methods) != 1 || methods[0] != kiro.MethodSessionSteer {
				return fmt.Errorf("应只经 _session/steer 投递，不加载会话、不发 prompt，实际请求为 %v", methods)
			}
			var p struct {
				SessionID string `json:"sessionId"`
				Message   string `json:"message"`
			}
			if err := json.Unmarshal(steerParams, &p); err != nil || p.SessionID != id || p.Message != c.Text {
				return fmt.Errorf("_session/steer 的参数应为会话 ID 与消息文本，实际为 %s", steerParams)
			}
		} else {
			if bridgeserver.CodeOf(err) != bridgeserver.CodeSessionBusy || receipt.Accepted {
				return fmt.Errorf("应返回 session_busy（steer %v、带图片 %v），实际为 %+v、%v", c.Steer, c.Images, receipt, err)
			}
			if !errors.As(err, new(*kiro.SessionBusyError)) {
				return errors.New("错误链上应保留 *kiro.SessionBusyError")
			}
			if len(methods) > 0 {
				return fmt.Errorf("忙会话不能 steer 时不应向 Kiro CLI 发请求，Fake 收到了 %v", methods)
			}
		}

		h.world.OpenGate(propBBusyGate)
		h.waitTurn(turn)
		h.waitReleased(id)
		return nil
	})
}
