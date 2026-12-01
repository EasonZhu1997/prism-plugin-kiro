package adapter

// 本文件测试骨架（任务 17.1）：接口断言、测试装置、Config 的默认值、errors.go 的错误构造与映射、control.go 的动作分发与
// target 解析，以及 adapter.go 的共用辅助。只断言骨架之后仍然成立的行为：桩方法被实现后，这些测试不需要修改。测试辅助
// 以 adapterTest 开头。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const adapterTestSession = "sess_adapter-test-1"

func adapterTestImplements[T any](v any) bool {
	_, ok := v.(T)
	return ok
}

// 覆盖：需求 7.10（Adapter 不实现能力声明为 false 的可选接口；设计列出的接口由 adapter.go 的编译期断言保证）
func TestAdapterOptionalInterfaces(t *testing.T) {
	var a any = (*Adapter)(nil)
	for name, implemented := range map[string]bool{
		"HistoryReader（adapter.readHistory）":                   adapterTestImplements[pluginbridge.HistoryReader](a),
		"StatusReader（adapter.readStatus）":                     adapterTestImplements[pluginbridge.StatusReader](a),
		"PluginWideSubscriber（adapter.subscribePlugin）":        adapterTestImplements[pluginbridge.PluginWideSubscriber](a),
		"AgentUsageReader（adapter.readAgentUsage）":             adapterTestImplements[pluginbridge.AgentUsageReader](a),
		"ManagedTerminalLauncher（adapter.openManagedTerminal）": adapterTestImplements[pluginbridge.ManagedTerminalLauncher](a),
	} {
		if implemented {
			t.Errorf("Adapter 不应实现 %s：Manifest 与 Capability 声明不支持该方法", name)
		}
	}
}

// TestAdapterHarness 确认测试装置能启动与关闭 Fake：ID 为 kiro；构造时只发一次 initialize；直接经 SessionManager 的 Turn
// 能结束并关闭会话（New 已设置钩子）；空闲会话的 interrupt 不向 Kiro CLI 发请求（桩返回“尚未实现”，实现后返回成功，
// 需求 15.4）；测试结束后 Fake 实例全部退出、没有打开的会话。
func TestAdapterHarness(t *testing.T) {
	var world *fakeacp.World
	t.Run("装置", func(t *testing.T) {
		h := harnessNew(t, harnessSessionScenario(adapterTestSession))
		world = h.world
		if got := h.a.ID(); got != "kiro" {
			t.Fatalf("ID() = %q，应为 kiro", got)
		}
		if n := h.log().Count(kiro.MethodInitialize); n != 1 {
			t.Fatalf("构造装置时应发送一次 initialize，实际 %d 次", n)
		}
		if _, ok := h.client.Initialized(); !ok {
			t.Fatal("装置默认启动 Fake 实例，client.Initialized 应为 true")
		}

		mark := h.mark()
		if err := h.a.Interrupt(h.reqCtx(), h.native(adapterTestSession), ""); err != nil && !harnessIsNotImplemented(err) {
			t.Fatalf("空闲会话的 interrupt 应返回成功（桩阶段返回“尚未实现”），实际为 %v", err)
		}
		if reqs := h.requestsSince(mark); len(reqs) > 0 {
			t.Fatalf("空闲会话的 interrupt 不应向 Kiro CLI 发请求，Fake 收到了 %s", reqs[0].Method)
		}

		rec := h.waitTurn(h.prompt(adapterTestSession, "装置测试"))
		if rec.Status != kiro.TurnCompleted || rec.Reply != "好的，已收到。" {
			t.Fatalf("Turn 应以 completed 结束并带 Fake 的默认回复，实际为 %s：%q", rec.Status, rec.Reply)
		}
		h.waitReleased(adapterTestSession)
		spans := h.log().Spans(adapterTestSession)
		if len(spans) != 1 || spans[0].Open.Method != kiro.MethodSessionLoad || spans[0].Close.Method != kiro.MethodSessionClose {
			t.Fatalf("Turn 应以 session/load 打开会话、结束后以 session/close 关闭，实际为 %+v", spans)
		}
		if n := len(h.callsFor(kiro.MethodSessionPrompt, adapterTestSession)); n != 1 {
			t.Fatalf("Fake 应收到一次 session/prompt，实际 %d 次", n)
		}
		observed := false
		for _, c := range h.observed() {
			if c.Method == kiro.MethodSessionPrompt && c.Err == nil {
				observed = true
			}
		}
		if !observed {
			t.Fatalf("ConnProvider 应观察到成功的 session/prompt，实际为 %+v", h.observed())
		}
		logged := false
		for _, line := range h.logLines() {
			if strings.Contains(line, "method="+kiro.MethodSessionClose) && strings.Contains(line, "session_id="+adapterTestSession) {
				logged = true
			}
		}
		if !logged {
			t.Fatalf("装置的日志中应有 kiro/client.go 写的会话关闭日志：%q", h.logLines())
		}
	})
	if world == nil {
		return
	}
	for _, p := range world.Processes() {
		select {
		case <-p.Done():
		case <-time.After(harnessTimeout):
			t.Fatalf("测试结束后 Fake 实例 %s 没有退出", p.Name())
		}
	}
	if open := world.OpenSessions(); len(open) > 0 {
		t.Fatalf("测试结束后 Fake 中仍有打开的会话：%v", open)
	}
}

// TestAdapterHarnessOptions 确认装置的选项生效：ManualClock 同时交给 Adapter 与 SessionManager，SessionManager 的配置
// （这里是 replayLimit）用于 session/load，假 Prober 返回设置的诊断。
func TestAdapterHarnessOptions(t *testing.T) {
	notInstalled := harnessReport(kiro.DiagnosticInput{LocateErr: errors.New("找不到 kiro-cli")})
	h := harnessNew(t, harnessSessionScenario(adapterTestSession), harnessManualClock(), harnessProbeReport(notInstalled),
		harnessSessionConfig(func(c *kiro.SessionManagerConfig) { c.ReplayLimit = 7 }))
	if h.manual == nil || h.a.clock != kiro.Clock(h.manual) {
		t.Fatal("harnessManualClock 应把 ManualClock 交给 Adapter")
	}
	start := h.a.now()
	h.manual.Advance(time.Minute)
	if got := h.a.now().Sub(start); got != time.Minute {
		t.Fatalf("推进 ManualClock 一分钟后 a.now() 应前进一分钟，实际前进 %v", got)
	}
	if r := h.prober.Probe(); r.Available || r.Diagnostic.State != kiro.DiagStateNotInstalled || h.prober.count() != 1 {
		t.Fatalf("假 Prober 应返回设置的诊断并计数，实际为 %+v（%d 次）", r, h.prober.count())
	}
	if r := harnessReadyReport(); !r.Available || r.Diagnostic.State != kiro.DiagStateReady || r.Diagnostic.ActualVersion != harnessKiroVersion {
		t.Fatalf("harnessReadyReport 应为 ready，实际为 %+v", r)
	}

	rec := h.waitTurn(h.prompt(adapterTestSession, "装置选项"))
	if !rec.EndedAt.Equal(h.manual.Now()) {
		t.Errorf("SessionManager 应使用 ManualClock：EndedAt 为 %v，ManualClock 为 %v", rec.EndedAt, h.manual.Now())
	}
	loads := h.callsFor(kiro.MethodSessionLoad, adapterTestSession)
	if len(loads) != 1 || !strings.Contains(string(loads[0].Params), `"replayLimit":7`) {
		t.Fatalf("session/load 应带 SessionManager 配置的 replayLimit 7：%v", loads)
	}
}

// TestAdapterHarnessScenarios 确认装置能读取一致性驱动与 Fake 示例的场景文件。
func TestAdapterHarnessScenarios(t *testing.T) {
	if sc := harnessConformanceScenario(t); len(sc.Sessions) == 0 || len(sc.Sessions[0].Turns) != 21 {
		t.Fatalf("一致性场景的第一个会话应有 21 个历史 Turn，实际为 %+v", sc.Sessions)
	}
	if sc := harnessExampleScenario(t); len(sc.Sessions) == 0 || sc.ListPageSize != 2 {
		t.Fatalf("示例场景应有预置会话且分页大小为 2，实际为 %d 个会话、分页 %d", len(sc.Sessions), sc.ListPageSize)
	}
}

// TestAdapterHarnessCollector 确认事件收集器按到达顺序收集、等待匹配的元素，并发现 channel 关闭。
func TestAdapterHarnessCollector(t *testing.T) {
	ch := make(chan pluginbridge.PluginEvent)
	stopped := false
	c := harnessCollect(t, func() { stopped = true }, (<-chan pluginbridge.PluginEvent)(ch))
	ch <- pluginbridge.PluginEvent{Type: eventSessionUpdated}
	ch <- pluginbridge.PluginEvent{Type: eventRunCompleted}
	if ev := c.waitFor("终态事件", func(e pluginbridge.PluginEvent) bool { return e.Type == eventRunCompleted }); ev.Type != eventRunCompleted {
		t.Fatalf("waitFor 返回了 %q", ev.Type)
	}
	close(ch)
	c.waitClosed("channel 关闭")
	if !c.isClosed() || len(c.snapshot()) != 2 || c.snapshot()[0].Type != eventSessionUpdated {
		t.Fatalf("收集器应按到达顺序保留 2 个事件并发现关闭，实际为 %+v", c.snapshot())
	}
	c.stop()
	if !stopped {
		t.Fatal("stop 应调用交给收集器的 cancel")
	}
}

// TestAdapterNewDefaults 确认 Config 的零值期限取默认值、显式的值原样保留，必填字段为 nil 时 New panic。
func TestAdapterNewDefaults(t *testing.T) {
	h := harnessNew(t, nil, harnessNotStarted(), harnessConfig(func(c *Config) { c.ResponseDeadline = 300 * time.Millisecond }))
	a := h.a
	for _, c := range []struct {
		name      string
		got, want time.Duration
	}{
		{"ResponseDeadline", a.responseDeadline, 300 * time.Millisecond},
		{"WaitLimit", a.waitLimit, DefaultWaitLimit},
		{"PollInterval", a.pollInterval, DefaultPollInterval},
		{"ProbeTimeout", a.probeTimeout, DefaultProbeTimeout},
		{"InterruptTimeout", a.interruptTimeout, DefaultInterruptTimeout},
		{"DraftTTL", a.draftTTL, DefaultDraftTTL},
		{"TurnRetention", a.turnRetention, kiro.DefaultTurnRetention},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v，应为 %v", c.name, c.got, c.want)
		}
	}
	if a.historyPageLimit != kiro.DefaultReplayLimit {
		t.Errorf("HistoryPageLimit = %d，应为 %d", a.historyPageLimit, kiro.DefaultReplayLimit)
	}
	if a.life == nil || a.life.Err() != nil {
		t.Error("New 之后 a.life 应可用且未取消")
	}
	if _, ok := h.client.Initialized(); ok {
		t.Error("harnessNotStarted 时不应启动 Fake 实例")
	}

	defer func() {
		if recover() == nil {
			t.Error("Config 缺少 Client、Sessions 与 Prober 时 New 应 panic")
		}
	}()
	New(Config{})
}

// 覆盖：需求 9.4、10.5、10.6、10.8、14.12、4.6、16.7、18.11、20.4（-32000 等错误到 Hub 错误的映射：session_in_use 的
// 提示含持有方名称且不含 pid、session_busy、额度与登录的固定提示、审批过期为 control_target_stale:、加载超时、其他错误
// 附脱敏的原始说明；error.code 经 bridgeserver.CodeOf 识别）
func TestAdapterMapError(t *testing.T) {
	a := &Adapter{red: redact.New(`C:\Users\tester`)}
	held := &kiro.SessionHeldElsewhereError{Holder: "Kiro IDE", ACP: &kiro.ACPError{Code: kiro.CodeServerError,
		Message: "This session is loaded in another program, Kiro IDE (pid 4242), which owns its execution."}}
	acp := &kiro.ACPError{Method: kiro.MethodSessionSetConfigOption, Code: -32603, Message: `无法写入 C:\Users\tester\proj\x.json`}
	cases := []struct {
		name string
		err  error
		code string
		msg  string
	}{
		{"会话被占用", held, bridgeserver.CodeSessionInUse,
			"该会话正由其他 Kiro 客户端（Kiro IDE）打开，请先在那边关闭该会话，或在 Prism 中新建会话"},
		{"会话被占用且持有方无法解析", fmt.Errorf("发送失败：%w", &kiro.SessionHeldElsewhereError{}), bridgeserver.CodeSessionInUse,
			"该会话正由其他 Kiro 客户端打开，请先在那边关闭该会话，或在 Prism 中新建会话"},
		{"会话忙", &kiro.SessionBusyError{SessionID: "s", RunID: "r"}, bridgeserver.CodeSessionBusy,
			"该会话正在执行任务，请等待当前任务结束或先中断任务"},
		{"额度用尽", &kiro.UsageLimitReachedError{}, bridgeserver.CodeAdapterError, "Kiro 账户本月用量已达上限，请升级套餐或下月再试"},
		{"需要登录", &kiro.AuthRequiredError{}, bridgeserver.CodeAdapterError, "需要登录 Kiro：请在终端运行 kiro-cli login 后重试"},
		{"审批已处理", kiro.ErrApprovalNotPending, bridgeserver.CodeAdapterError, "control_target_stale: 审批请求不存在或已经处理"},
		{"审批动作无效", kiro.ErrApprovalOptionInvalid, bridgeserver.CodeAdapterError, "control_target_stale: 审批动作不是该审批请求提供的选项"},
		{"加载超时", fmt.Errorf("%w（%w）", kiro.ErrLoadTimeout, context.DeadlineExceeded), bridgeserver.CodeAdapterError,
			"加载会话超时，Kiro CLI 没有在期限内打开该会话"},
		{"未公布的方法", &kiro.NotAdvertisedError{Method: kiro.MethodKiroSessionRename}, bridgeserver.CodeAdapterError,
			"Kiro CLI 没有公布 _kiro/session/rename 方法，插件只调用已公布的方法，请求未发送"},
		{"连接断开", fmt.Errorf("调用失败：%w", kiro.ErrConnClosed), bridgeserver.CodeAdapterError,
			"发送消息失败：与 Kiro CLI 的连接已断开，请稍后重试"},
		{"期限到达", context.DeadlineExceeded, bridgeserver.CodeAdapterError, "发送消息超时：Kiro CLI 没有在期限内响应，请稍后重试"},
		{"其他 ACP 错误", acp, bridgeserver.CodeAdapterError,
			`发送消息失败：Kiro CLI 对 session/set_config_option 返回错误 -32603：无法写入 ~\proj\x.json`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := a.mapError(c.err, "发送消息")
			if got == nil {
				t.Fatal("mapError 不应返回 nil")
			}
			if got.Error() != c.msg {
				t.Errorf("消息 = %q，应为 %q", got.Error(), c.msg)
			}
			if code := bridgeserver.CodeOf(got); code != c.code {
				t.Errorf("error.code = %q，应为 %q", code, c.code)
			}
			if strings.Contains(got.Error(), "4242") || strings.Contains(got.Error(), "pid") {
				t.Errorf("消息不应含持有方的 pid：%q", got.Error())
			}
			if !errors.Is(got, c.err) {
				t.Error("映射后的错误应保留原始错误，errors.Is 可用")
			}
			if again := a.mapError(got, "其他操作"); again != got {
				t.Error("已映射的错误应原样返回")
			}
		})
	}
	if a.mapError(nil, "发送消息") != nil {
		t.Error("mapError(nil) 应返回 nil")
	}
	var busy *kiro.SessionBusyError
	if !errors.As(a.mapError(&kiro.SessionBusyError{RunID: "r"}, ""), &busy) || !errors.Is(a.mapError(busy, ""), kiro.ErrSessionBusy) {
		t.Error("session_busy 的错误链上应保留 *kiro.SessionBusyError 与 kiro.ErrSessionBusy")
	}
}

// 覆盖：需求 8.9、12.10、10.10、18.12（control_target_stale:、draft_stale、参数错误与不支持的动作的错误构造；带错误码的
// 错误经 %w 包装后错误码仍然有效）
func TestAdapterErrorConstructors(t *testing.T) {
	stale := errSessionNotFound("sess_x")
	if !isStaleTarget(stale) || !strings.HasPrefix(stale.Error(), "control_target_stale: ") || !strings.Contains(stale.Error(), "sess_x") {
		t.Errorf("errSessionNotFound 应以 control_target_stale: 开头并指出会话：%q", stale.Error())
	}
	if draft := draftStale("草稿不存在"); !isDraftStale(draft) || draft.Error() != "draft_stale: 草稿不存在" {
		t.Errorf("draftStale 的消息不正确：%q", draft.Error())
	}
	if err := invalidParams("消息既没有文本也没有附件"); err.Error() != "参数错误：消息既没有文本也没有附件" || bridgeserver.CodeOf(err) != bridgeserver.CodeAdapterError {
		t.Errorf("invalidParams 的消息或错误码不正确：%q", err.Error())
	}
	if err := notImplemented("adapter.send"); err.Error() != "adapter.send 尚未实现" || !harnessIsNotImplemented(err) {
		t.Errorf("notImplemented 的消息不正确或不满足 errors.Is(err, errNotImplemented)：%q", err.Error())
	}
	want := "不支持的会话控制动作“pin”，支持的动作：model.switch、rename"
	if err := unsupportedAction("会话控制", "pin", []string{"model.switch", "rename"}); err.Error() != want {
		t.Errorf("unsupportedAction 的消息 = %q，应为 %q", err.Error(), want)
	}
	wrapped := fmt.Errorf("外层说明：%w", sessionBusy("该会话正在执行任务，暂时不能删除", nil))
	if code := bridgeserver.CodeOf(wrapped); code != bridgeserver.CodeSessionBusy {
		t.Errorf("经 %%w 包装的 session_busy 错误码 = %q", code)
	}
	if code := bridgeserver.CodeOf(sessionInUse(nil)); code != bridgeserver.CodeSessionInUse {
		t.Errorf("sessionInUse(nil) 的错误码 = %q", code)
	}
}

// 覆盖：需求 18.12（不支持的会话控制与草稿控制动作返回列出受支持动作的中文错误，不调用 Kiro CLI）
func TestAdapterControlUnsupportedAction(t *testing.T) {
	h := harnessNew(t, harnessSessionScenario(adapterTestSession))
	mark := h.mark()
	_, err := h.a.ControlSession(h.reqCtx(), pluginbridge.ControlSessionRequest{Session: h.native(adapterTestSession), Action: "pin"})
	if err == nil || !strings.Contains(err.Error(), "pin") || !strings.Contains(err.Error(), actionModelSwitch) || !strings.Contains(err.Error(), "支持的动作") {
		t.Errorf("不支持的会话控制动作应返回列出受支持动作的中文错误，实际为 %v", err)
	}
	_, err = h.a.ControlDraft(h.reqCtx(), pluginbridge.DraftControlRequest{DraftID: "draft-1", Action: "rename"})
	if err == nil || !strings.Contains(err.Error(), "rename") || !strings.Contains(err.Error(), actionPlanSet) {
		t.Errorf("不支持的草稿控制动作应返回列出受支持动作的中文错误，实际为 %v", err)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Errorf("不支持的动作不应调用 Kiro CLI，Fake 收到了 %s", reqs[0].Method)
	}
}

// TestAdapterActionAndTargetParsing 确认动作名的规范化（不区分大小写，下划线等同点）与 target 的解析。
func TestAdapterActionAndTargetParsing(t *testing.T) {
	for in, want := range map[string]string{
		"Model_Switch":           actionModelSwitch,
		" CONVERSATION_SELECT ":  actionConversationSelect,
		"plan.set":               actionPlanSet,
		"Permission.Switch":      actionPermissionSwitch,
		"reasoning_switch":       actionReasoningSwitch,
		"DELETE":                 actionDelete,
		"conversation.select_x ": "conversation.select.x",
	} {
		if got := normalizeAction(in); got != want {
			t.Errorf("normalizeAction(%q) = %q，应为 %q", in, got, want)
		}
	}
	for _, c := range []struct {
		target any
		want   string
	}{
		{map[string]any{"option_id": " claude-sonnet-4.5 "}, "claude-sonnet-4.5"},
		{map[string]any{"id": "off"}, "off"},
		{map[string]any{"option_id": "", "value": "high"}, "high"},
		{"auto", "auto"},
		{map[string]any{"option_id": 3}, ""},
		{nil, ""},
	} {
		if got := targetOptionID(c.target); got != c.want {
			t.Errorf("targetOptionID(%v) = %q，应为 %q", c.target, got, c.want)
		}
	}
	for _, c := range []struct {
		target      any
		enabled, ok bool
	}{
		{map[string]any{"enabled": true}, true, true},
		{map[string]any{"enabled": false}, false, true},
		{false, false, true},
		{map[string]any{"enabled": "true"}, false, false},
		{nil, false, false},
	} {
		if enabled, ok := targetEnabled(c.target); enabled != c.enabled || ok != c.ok {
			t.Errorf("targetEnabled(%v) = (%v, %v)，应为 (%v, %v)", c.target, enabled, ok, c.enabled, c.ok)
		}
	}
	for action, want := range map[string]string{
		actionModelSwitch:      kiro.ConfigIDModel,
		actionReasoningSwitch:  kiro.ConfigIDEffortLevel,
		actionPermissionSwitch: kiro.ConfigIDAutopilot,
	} {
		if got, ok := switchConfigID(action); !ok || got != want {
			t.Errorf("switchConfigID(%q) = (%q, %v)，应为 (%q, true)", action, got, ok, want)
		}
	}
	if _, ok := switchConfigID(actionPlanSet); ok {
		t.Error("plan.set 调用 session/set_mode，switchConfigID 应返回 ok 为 false")
	}
}

// TestAdapterWithTimeout 确认 withTimeout 在注入的时钟上计时：推进 ManualClock 后到期，Err 为 DeadlineExceeded，派生的
// context 也能用 deadlineExceeded 识别；父 context 先取消时为 Canceled。
func TestAdapterWithTimeout(t *testing.T) {
	clock := kiro.NewManualClock(time.Time{})
	a := &Adapter{clock: clock}
	ctx, cancel := a.withTimeout(context.Background(), 2*time.Second)
	defer cancel()
	child, childCancel := context.WithCancel(ctx)
	defer childCancel()
	if ctx.Err() != nil {
		t.Fatal("期限到达之前 ctx 不应结束")
	}
	wait, waitCancel := context.WithTimeout(context.Background(), harnessTimeout)
	defer waitCancel()
	if err := clock.WaitPending(wait, 1); err != nil {
		t.Fatalf("withTimeout 应在时钟上建立计时器：%v", err)
	}
	clock.Advance(2 * time.Second)
	select {
	case <-child.Done():
	case <-wait.Done():
		t.Fatal("推进时钟之后 ctx 没有到期")
	}
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) || !deadlineExceeded(ctx) || !deadlineExceeded(child) {
		t.Fatalf("到期后 Err 应为 DeadlineExceeded，派生的 context 也应识别为到期：%v、%v", ctx.Err(), child.Err())
	}

	parent, parentCancel := context.WithCancel(context.Background())
	ctx2, cancel2 := a.withTimeout(parent, time.Hour)
	defer cancel2()
	parentCancel()
	<-ctx2.Done()
	if !errors.Is(ctx2.Err(), context.Canceled) || deadlineExceeded(ctx2) {
		t.Fatalf("父 context 取消时 Err 应为 Canceled，实际为 %v", ctx2.Err())
	}
	cancel2()
	if pending := clock.Pending(); len(pending) != 0 {
		t.Errorf("cancel 之后计时器应已停止，仍有 %v", pending)
	}
}

// TestAdapterHelpers 确认 sessionIDOf、truncateText 与 errField（带 session_id 的日志不得出现 session/new、session/load、
// session/close，真实冒烟的日志约定）。
func TestAdapterHelpers(t *testing.T) {
	if got := sessionIDOf(pluginbridge.NativeSession{NativeSessionID: "sess_a", NativeThreadID: "sess_b"}); got != "sess_a" {
		t.Errorf("sessionIDOf 应优先取 NativeSessionID，实际为 %q", got)
	}
	if got := sessionIDOf(pluginbridge.NativeSession{NativeThreadID: "sess_b"}); got != "sess_b" {
		t.Errorf("NativeSessionID 为空时应取 NativeThreadID，实际为 %q", got)
	}
	if got := sessionIDOf(pluginbridge.NativeSession{NativeSessionID: "  "}); got != "" {
		t.Errorf("两者都为空白时应返回空串，实际为 %q", got)
	}
	for _, c := range []struct {
		in    string
		limit int
		want  string
	}{
		{"你好世界", 3, "你好…"},
		{"你好世界", 4, "你好世界"},
		{"abc", 0, ""},
	} {
		if got := truncateText(c.in, c.limit); got != c.want {
			t.Errorf("truncateText(%q, %d) = %q，应为 %q", c.in, c.limit, got, c.want)
		}
	}

	var buf harnessLogBuf
	logger := redact.NewLogger(&buf, redact.New())
	logger.Warn("测试日志", redact.String("session_id", "sess_x"), errField(&kiro.ACPError{Method: kiro.MethodSessionLoad, Code: -32603, Message: "boom"}))
	logger.Warn("测试日志", redact.String("session_id", "sess_y"), errField(errors.New("普通错误")))
	logger.Warn("测试日志", errField(nil))
	lines := buf.lines()
	if len(lines) != 3 {
		t.Fatalf("应写出 3 行日志，实际为 %d 行：%q", len(lines), lines)
	}
	if strings.Contains(lines[0], kiro.MethodSessionLoad) || !strings.Contains(lines[0], "error_kind=") {
		t.Errorf("错误文本含 session/load 时只应记录分类：%q", lines[0])
	}
	if !strings.Contains(lines[1], "普通错误") {
		t.Errorf("普通错误应照常记录：%q", lines[1])
	}
	if strings.Contains(lines[2], "error") {
		t.Errorf("nil 错误不应写出 error 字段：%q", lines[2])
	}
}
