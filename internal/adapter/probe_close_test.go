package adapter

// 本文件测试 probe.go 的 adapter.close（任务 17.2）：关闭顺序（先取消生命周期并关闭 SessionManager：session/cancel、
// session/close，最后结束 Kiro_ACP_Process）、重复与并发调用、5 秒的上限，以及关闭时结束订阅、历史流与 waitForRun 的
// 等待（依赖其他任务，检测到桩时跳过）。测试辅助以 probeTest 开头，共用的辅助在 probe_capability_test.go。

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// probeTestHangScenario 返回预置空闲会话的场景，其中 prompt 受理后一直进行，直到 session/cancel 或 session/close。
func probeTestHangScenario(sessionIDs ...string) *fakeacp.Scenario {
	sc := harnessSessionScenario(sessionIDs...)
	sc.Prompt.Default = &fakeacp.TurnSpec{Hang: true}
	return sc
}

// 覆盖：需求 4.12（adapter.close 依次取消适配器的生命周期、关闭 SessionManager——对 Active_Turn 发 session/cancel、对
// 每个 Loaded_Session 发 session/close——最后才结束 Kiro_ACP_Process；Turn 以 interrupted 结束）
func TestProbeCloseOrder(t *testing.T) {
	const sessA, sessB = "sess_probe-close-a", "sess_probe-close-b"
	// snapshot 是 CloseProcess 被调用时（结束进程之前）的状态。
	type snapshot struct {
		lifeDone      bool
		managerClosed bool
		cancels       []string // 收到 session/cancel 的会话
		closes        []string // 收到 session/close 的会话
		open          []string // 仍打开的会话
	}
	snaps := make(chan snapshot, 4)
	var h *harness
	h = harnessNew(t, probeTestHangScenario(sessA, sessB), harnessConfig(func(c *Config) {
		next := c.CloseProcess
		c.CloseProcess = func() error {
			log := h.log()
			s := snapshot{lifeDone: h.a.life.Err() != nil, open: log.OpenSessions()}
			_, err := h.sm.Acquire(context.Background(), sessB, h.cwdOf(sessB))
			s.managerClosed = errors.Is(err, kiro.ErrSessionManagerClosed)
			for _, r := range log.NotificationsIn(kiro.MethodSessionCancel) {
				s.cancels = append(s.cancels, r.SessionID)
			}
			for _, r := range log.Calls(kiro.MethodSessionClose) {
				s.closes = append(s.closes, r.SessionID)
			}
			snaps <- s
			return next()
		}
	}))

	turn := h.prompt(sessA, "一直进行的任务")
	if !turn.IsAcked() {
		t.Fatal("Turn 应已受理")
	}
	lease, err := h.sm.Acquire(h.reqCtx(), sessB, h.cwdOf(sessB))
	if err != nil {
		t.Fatalf("加载会话 %s 失败：%v", sessB, err)
	}
	defer lease.Release()
	if open := h.log().OpenSessions(); !slices.Equal(open, []string{sessA, sessB}) {
		t.Fatalf("关闭之前两个会话都应打开，实际为 %v", open)
	}

	if err := h.a.Close(h.reqCtx()); err != nil {
		t.Fatalf("adapter.close 失败：%v", err)
	}
	var s snapshot
	select {
	case s = <-snaps:
	default:
		t.Fatal("adapter.close 应调用 CloseProcess")
	}
	if !s.lifeDone {
		t.Error("结束进程之前应已取消适配器的生命周期（lifeCancel）")
	}
	if !s.managerClosed {
		t.Error("结束进程之前 SessionManager 应已关闭，之后的 Acquire 返回 ErrSessionManagerClosed")
	}
	if !slices.Contains(s.cancels, sessA) {
		t.Errorf("结束进程之前应对 Active_Turn 所在的会话 %s 发 session/cancel，实际收到 session/cancel 的会话为 %v", sessA, s.cancels)
	}
	slices.Sort(s.closes)
	if !slices.Equal(s.closes, []string{sessA, sessB}) {
		t.Errorf("结束进程之前应对每个 Loaded_Session 各发一次 session/close，实际为 %v", s.closes)
	}
	if len(s.open) > 0 {
		t.Errorf("结束进程之前不应还有打开的会话：%v", s.open)
	}
	if n := h.processCloses(); n != 1 {
		t.Errorf("CloseProcess 应调用一次，实际 %d 次", n)
	}
	if rec := h.waitTurn(turn); rec.Status != kiro.TurnInterrupted {
		t.Errorf("adapter.close 取消的 Turn 应以 interrupted 结束，实际为 %s", rec.Status)
	}
}

// 覆盖：需求 4.12（adapter.close 可以重复调用，包括并发调用：只关闭一次、只调用一次 CloseProcess，之后的调用返回第一次
// 的结果；结束进程出错时返回带原始错误的中文错误）
func TestProbeCloseIdempotent(t *testing.T) {
	procErr := errors.New("模拟的结束进程错误")
	var calls atomic.Int32
	a, _ := probeTestAdapter(t, probeTestDeps{
		prober: &harnessProber{report: harnessReadyReport()},
		closeProcess: func() error {
			calls.Add(1)
			return procErr
		},
	})
	errs := make([]error, 3)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = a.Close(context.Background())
		}()
	}
	wg.Wait()
	errs[2] = a.Close(context.Background())

	err := errs[0]
	if err == nil || !errors.Is(err, procErr) {
		t.Fatalf("CloseProcess 出错时 adapter.close 应返回带原始错误的错误，实际为 %v", err)
	}
	if !strings.Contains(err.Error(), "结束 Kiro CLI 进程时出错") || !strings.Contains(err.Error(), procErr.Error()) {
		t.Errorf("错误应以中文说明结束进程失败及其原因：%q", err.Error())
	}
	if code := bridgeserver.CodeOf(err); code != bridgeserver.CodeAdapterError {
		t.Errorf("error.code 应为 adapter_error，实际为 %q", code)
	}
	if errs[1] != err || errs[2] != err {
		t.Errorf("之后的调用应返回第一次的结果：%v、%v、%v", errs[0], errs[1], errs[2])
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("CloseProcess 应只调用一次，实际 %d 次", n)
	}
	if a.life.Err() == nil {
		t.Error("adapter.close 之后适配器的生命周期应已取消")
	}
}

// 覆盖：需求 4.12（adapter.close 在 5 秒内返回：CloseProcess 一直不返回时，在注入的时钟上到达 5 秒的期限即返回说明超时的
// 错误，不提前返回；之后的调用返回同一结果，不再调用 CloseProcess）
func TestProbeCloseTimeout(t *testing.T) {
	clock := kiro.NewManualClock(time.Time{})
	release := make(chan struct{})
	var calls atomic.Int32
	a, _ := probeTestAdapter(t, probeTestDeps{
		prober: &harnessProber{report: harnessReadyReport()},
		clock:  clock,
		closeProcess: func() error {
			calls.Add(1)
			<-release
			return nil
		},
	})
	t.Cleanup(func() { close(release) })

	done := make(chan error, 1)
	go func() { done <- a.Close(context.Background()) }()
	deadline := time.Now().Add(harnessTimeout)
	for calls.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("adapter.close 应调用 CloseProcess")
		}
		time.Sleep(time.Millisecond)
	}
	if pending := clock.Pending(); len(pending) != 1 || pending[0] != probeCloseTimeout {
		t.Fatalf("结束进程时应只剩 adapter.close 的 5 秒期限，实际待触发的计时器为 %v", pending)
	}
	clock.Advance(probeCloseTimeout - time.Millisecond)
	probeTestNotReady(t, done, "CloseProcess 不返回时 adapter.close ")
	clock.Advance(time.Millisecond)
	err := probeTestReceive(t, done, "期限到达后 adapter.close 返回")
	if !errors.Is(err, probeErrProcessTimeout) || !strings.Contains(err.Error(), "结束 Kiro CLI 进程时出错") {
		t.Fatalf("CloseProcess 超时时 adapter.close 应返回说明超时的中文错误，实际为 %v", err)
	}
	if again := a.Close(context.Background()); again != err || calls.Load() != 1 {
		t.Errorf("之后的调用应返回同一结果且不再调用 CloseProcess：%v，CloseProcess 调用了 %d 次", again, calls.Load())
	}
}

// 覆盖：需求 4.12（adapter.close 结束 waitForRun 的等待、全部订阅与历史流）。三者分别依赖任务 21.1（WaitForRun）、19.2
// （Subscribe 与 closeSubscriptions）与 25.1（ReadHistoryStream 与 closeHistoryStreams），检测到桩时跳过对应子测试。
func TestProbeCloseEndsWaitsAndStreams(t *testing.T) {
	const sess = "sess_probe-close-streams"

	t.Run("waitForRun", func(t *testing.T) {
		h := harnessNew(t, probeTestHangScenario(sess))
		turn := h.prompt(sess, "一直进行的任务")
		type result struct {
			ev  pluginbridge.PluginEvent
			err error
		}
		ch := make(chan result, 1)
		go func() {
			ev, err := h.a.WaitForRun(h.ctx, h.native(sess), turn.RunID())
			ch <- result{ev, err}
		}()
		select {
		case r := <-ch:
			if harnessIsNotImplemented(r.err) {
				t.Skip("依赖任务 21.1：WaitForRun 仍是桩")
			}
			t.Fatalf("Turn 进行中时 waitForRun 不应返回，实际返回 %+v、%v", r.ev, r.err)
		case <-time.After(100 * time.Millisecond):
		}
		if err := h.a.Close(h.reqCtx()); err != nil {
			t.Fatalf("adapter.close 失败：%v", err)
		}
		probeTestReceive(t, ch, "adapter.close 之后 waitForRun 结束")
	})

	t.Run("subscribe", func(t *testing.T) {
		h := harnessNew(t, harnessSessionScenario(sess))
		ctx, cancel := context.WithCancel(h.ctx)
		defer cancel()
		events, err := h.a.Subscribe(ctx, h.native(sess))
		if harnessIsNotImplemented(err) {
			t.Skip("依赖任务 19.2：Subscribe 与 closeSubscriptions 仍是桩")
		}
		if err != nil {
			t.Fatalf("Subscribe 失败：%v", err)
		}
		sub := harnessCollect(t, cancel, events)
		if err := h.a.Close(h.reqCtx()); err != nil {
			t.Fatalf("adapter.close 失败：%v", err)
		}
		sub.waitClosed("adapter.close 之后订阅的 channel 关闭")
	})

	t.Run("readHistoryStream", func(t *testing.T) {
		h := harnessNew(t, harnessSessionScenario(sess))
		ctx, cancel := context.WithCancel(h.ctx)
		defer cancel()
		events, err := h.a.ReadHistoryStream(ctx, h.native(sess), pluginbridge.HistoryStreamRequest{StreamID: "probe-close", Limit: 5, Live: true})
		if harnessIsNotImplemented(err) {
			t.Skip("依赖任务 25.1：ReadHistoryStream 与 closeHistoryStreams 仍是桩")
		}
		if err != nil {
			t.Fatalf("ReadHistoryStream 失败：%v", err)
		}
		hs := harnessCollect(t, cancel, events)
		if err := h.a.Close(h.reqCtx()); err != nil {
			t.Fatalf("adapter.close 失败：%v", err)
		}
		hs.waitClosed("adapter.close 之后历史流的 channel 关闭")
	})
}
