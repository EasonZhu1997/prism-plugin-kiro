package adapter

// Feature: prism-plugin-kiro, Property 21: 发送确认与可见性回执
// 覆盖：需求 10.2、10.3、10.4
//
// 随机设置 Fake 的 prompt 受理方式与时机，以及 session/load 响应之后尾随的状态更新（组数、延迟、是否带 config_option_update）：
//   - 期限内受理（user_message_id_assigned 或 turn_start，受理前可有 config_option_update，受理有随机延迟）：send 返回
//     Accepted 与 Visible 为 true、NativeMessageID 为 Run_ID、CanonicalNativeSessionID 为 sessionId 的回执，返回时 Fake 已发出
//     受理信号，并且 Turn 尚未结束（send 在 Turn 结束前返回）。
//   - 期限内没有受理：时钟（kiro.ManualClock）推进 28 秒之后返回 Accepted 为 true、Visible 为 false 的回执，Turn 继续被跟踪；
//     加载尾随的状态更新与 prompt 之前的 config_option_update 不算受理。
//   - 受理之前出错：send 返回错误，没有 Active_Turn，会话已关闭。

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	propBReceiptAckWithin    = iota // 期限内受理，user_message_id_assigned 在前
	propBReceiptAckTurnStart        // 期限内受理，以 turn_start 为第一条受理信号
	propBReceiptNoAck               // 期限内既无受理也无错误
	propBReceiptError               // 受理之前出错
	propBReceiptModes
)

const propBReceiptSession = "sess_pb21"

type propBReceiptCase struct {
	Mode            int
	AckDelayMs      int  // 写出 prompt 之后到受理信号的延迟（期限内受理时）
	NoLeadingConfig bool // prompt 之前不推送 config_option_update
	TrailingRepeat  int  // 加载响应之后尾随状态更新的组数，0 表示没有
	TrailingDelayMs int  // 尾随更新相对加载响应的延迟
	TrailingConfig  bool // 尾随更新另含 config_option_update
	ErrPreset       string
}

func propBGenReceipt(r *rand.Rand) propBReceiptCase {
	return propBReceiptCase{
		Mode:            r.Intn(propBReceiptModes),
		AckDelayMs:      r.Intn(40),
		NoLeadingConfig: r.Intn(2) == 0,
		TrailingRepeat:  r.Intn(4),
		TrailingDelayMs: r.Intn(30),
		TrailingConfig:  r.Intn(2) == 0,
		ErrPreset:       propBPick(r, []string{fakeacp.PresetInternal, fakeacp.PresetUsageLimit}),
	}
}

// propBAckSignals 返回 Fake 已发出的受理信号数（user_message_id_assigned 与 turn_start 两种 session_info_update）。
func propBAckSignals(l *fakeacp.Log) int {
	n := 0
	for _, r := range l.NotificationsOut("session/update") {
		switch r.UpdateKind() {
		case "session_info_update/" + kiro.InfoUserMessageIDAssigned, "session_info_update/" + kiro.InfoTurnStart:
			n++
		}
	}
	return n
}

func TestPropertyBSendReceiptAndVisibility(t *testing.T) {
	propBCheck(t, 2101, propBGenReceipt, func(t *testing.T, c propBReceiptCase) error {
		const gate = "pb21-gate"
		sc := harnessSessionScenario(propBReceiptSession)
		sc.Load = fakeacp.LoadSpec{
			NoTrailing: c.TrailingRepeat == 0, TrailingRepeat: c.TrailingRepeat, TrailingDelayMs: c.TrailingDelayMs, TrailingConfigUpdate: c.TrailingConfig,
		}
		turn := fakeacp.TurnSpec{NoLeadingConfigUpdate: c.NoLeadingConfig}
		switch c.Mode {
		case propBReceiptAckWithin, propBReceiptAckTurnStart:
			turn.AckDelayMs = c.AckDelayMs
			turn.Steps = []fakeacp.Step{{Type: fakeacp.StepGate, Name: gate}} // 受理之后 Turn 一直进行到闸门打开
			if c.Mode == propBReceiptAckTurnStart {
				turn.Ack = fakeacp.AckTurnStart
			}
		case propBReceiptNoAck:
			turn.Ack, turn.Hang, turn.CancelDelayMs = fakeacp.AckNone, true, 10
		case propBReceiptError:
			turn.ErrorBeforeAck, turn.Error = true, &fakeacp.ErrorSpec{Preset: c.ErrPreset}
		}
		sc.Prompt.Default = &turn
		h := harnessNew(t, sc, harnessManualClock())

		type result struct {
			receipt pluginbridge.SendReceipt
			err     error
		}
		done := make(chan result, 1)
		go func() {
			receipt, err := h.a.Send(h.reqCtx(), h.native(propBReceiptSession), harnessMessage("你好"))
			done <- result{receipt, err}
		}()
		wait := func() (result, error) {
			select {
			case r := <-done:
				return r, nil
			case <-time.After(harnessTimeout):
				return result{}, errors.New("等待 send 返回超时")
			}
		}

		switch c.Mode {
		case propBReceiptNoAck:
			// 等 prompt 已写出、尾随的状态更新已由 Fake 发出、期限计时器已建立，再推进时钟。
			h.waitLog("prompt 与尾随的状态更新", func(l *fakeacp.Log) bool {
				return l.Count(kiro.MethodSessionPrompt) == 1 &&
					propBCountUpdates(l, kiro.UpdateAvailableCommands) >= c.TrailingRepeat
			})
			ctx, cancel := context.WithTimeout(h.ctx, harnessTimeout)
			defer cancel()
			if err := h.manual.WaitPending(ctx, 1); err != nil {
				return fmt.Errorf("send 的期限计时器没有建立：%v", err)
			}
			select {
			case r := <-done:
				return fmt.Errorf("期限到达之前 send 不应返回（没有受理信号，状态更新不算受理），实际返回 %+v、%v", r.receipt, r.err)
			default:
			}
			h.manual.Advance(DefaultResponseDeadline)
			r, err := wait()
			if err != nil {
				return err
			}
			if r.err != nil || !r.receipt.Accepted || r.receipt.Visible || r.receipt.Detail != sendDetailNotAcked {
				return fmt.Errorf("期限内没有受理时应返回 Accepted 为 true、Visible 为 false 的回执，实际为 %+v、%v", r.receipt, r.err)
			}
			if n := propBAckSignals(h.log()); n != 0 {
				return fmt.Errorf("前提：Fake 不应发出受理信号，实际 %d 条", n)
			}
			active, ok := h.sm.ActiveTurn(propBReceiptSession)
			if !ok || active.RunID() != r.receipt.NativeMessageID || active.IsAcked() {
				return errors.New("没有受理的 Turn 应继续作为 Active_Turn 被跟踪")
			}
			if err := h.a.Interrupt(h.reqCtx(), h.native(propBReceiptSession), ""); err != nil {
				return fmt.Errorf("中断仍在跟踪的 Turn 失败：%v", err)
			}
			h.waitTurn(active)
			h.waitReleased(propBReceiptSession)

		case propBReceiptError:
			r, err := wait()
			if err != nil {
				return err
			}
			if r.err == nil || r.receipt.Accepted {
				return fmt.Errorf("受理之前出错时 send 应返回错误，实际为 %+v、%v", r.receipt, r.err)
			}
			if _, ok := h.sm.ActiveTurn(propBReceiptSession); ok || h.sm.IsOpen(propBReceiptSession) {
				return errors.New("被拒的 prompt 返回时不应留下 Active_Turn，会话应已关闭")
			}
			h.waitReleased(propBReceiptSession)

		default:
			r, err := wait()
			if err != nil {
				return err
			}
			if r.err != nil {
				return fmt.Errorf("期限内受理时 send 应成功，实际为 %v", r.err)
			}
			rc := r.receipt
			if !rc.Accepted || !rc.Visible || rc.CanonicalNativeSessionID != propBReceiptSession || rc.CanonicalNativeThreadID != propBReceiptSession {
				return fmt.Errorf("期限内受理时应返回 Accepted 与 Visible 为 true 的回执，实际为 %+v", rc)
			}
			if n := propBAckSignals(h.log()); n == 0 {
				return errors.New("send 返回 Visible 为 true 时，Fake 应已发出受理信号")
			}
			active, ok := h.sm.ActiveTurn(propBReceiptSession)
			if !ok || active.RunID() != rc.NativeMessageID || !active.IsAcked() {
				return fmt.Errorf("NativeMessageID 应是已受理的 Active_Turn 的 Run_ID，实际回执 %+v", rc)
			}
			if _, ended := active.Record(); ended {
				return errors.New("send 应在 Turn 结束之前返回")
			}
			h.world.OpenGate(gate)
			h.waitTurn(active)
			h.waitReleased(propBReceiptSession)
		}
		return nil
	})
}

// propBCountUpdates 返回 Fake 已发出的某类 session/update 的数量（fakeacp.Record.UpdateKind）。
func propBCountUpdates(l *fakeacp.Log, kind string) int {
	n := 0
	for _, r := range l.NotificationsOut("session/update") {
		if r.UpdateKind() == kind {
			n++
		}
	}
	return n
}
