package adapter

// 本文件测试 probe.go 的 adapter.probe 与 adapter.discover（任务 17.2）：能力声明与 pluginbridge-plugin.yaml、package.json
// 一致，诊断快照原样上报（未安装、启动中、需要登录、ready），以真实 kiro.Supervisor 为 Prober 时未安装也成功返回并每次
// 重新查找，Prober 阻塞时 10 秒的上限，以及 discover 的 Verified 规则。adapter.close 的测试在 probe_close_test.go，冷启动
// 等待（D12）的测试在 probe_coldstart_test.go。测试辅助以 probeTest 开头。

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
	"gopkg.in/yaml.v3"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const probeTestSession = "sess_probe-test-1"

// ---- Manifest 与 package.json ----

// probeTestManifest 是测试用到的 pluginbridge-plugin.yaml 字段。
type probeTestManifest struct {
	ID              string          `yaml:"id"`
	Version         string          `yaml:"version"`
	IntegrationMode string          `yaml:"integration_mode"`
	Capabilities    map[string]bool `yaml:"capabilities"`
}

// probeTestRepoFile 读取仓库根目录下的文件（测试的工作目录是 internal/adapter）。
func probeTestRepoFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", name))
	if err != nil {
		t.Fatalf("读取 %s 失败：%v", name, err)
	}
	return data
}

// probeTestReadManifest 用 gopkg.in/yaml.v3 解析 pluginbridge-plugin.yaml。
func probeTestReadManifest(t *testing.T) probeTestManifest {
	t.Helper()
	var m probeTestManifest
	if err := yaml.Unmarshal(probeTestRepoFile(t, "pluginbridge-plugin.yaml"), &m); err != nil {
		t.Fatalf("解析 pluginbridge-plugin.yaml 失败：%v", err)
	}
	return m
}

// probeTestWireFlags 返回 Capability 线上形状（snake_case，与 bridgeserver 写给 Hub 的一致）中的能力标志，即
// native_visible_* 与 can_* 键。
func probeTestWireFlags(t *testing.T, c pluginbridge.Capability) map[string]bool {
	t.Helper()
	data, err := bridgeserver.MarshalWire(c)
	if err != nil {
		t.Fatalf("编码 Capability 失败：%v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatalf("解析 Capability 的线上形状失败：%v", err)
	}
	flags := map[string]bool{}
	for key, v := range wire {
		if !strings.HasPrefix(key, "can_") && !strings.HasPrefix(key, "native_visible_") {
			continue
		}
		b, ok := v.(bool)
		if !ok {
			t.Fatalf("能力标志 %s 不是布尔值：%v", key, v)
		}
		flags[key] = b
	}
	return flags
}

// ---- 断言辅助 ----

func probeTestHasHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// probeTestCheckDiagnostic 检查每个 probe 结果都应成立的不变量：标识字段、Agent_Diagnostic 的 component 与 facts（需求
// 7.6、7.7）；Available 为 false 时 UnavailableReason 等于 summary、summary 与 detail 为中文、actions 含 recheck（需求
// 7.8、7.9）；Available 为 true 时诊断为 ready。
func probeTestCheckDiagnostic(t *testing.T, c pluginbridge.Capability) {
	t.Helper()
	if c.PluginID != PluginID || c.IntegrationMode != pluginbridge.IntegrationModeProtocolNative || c.VisibilitySurface != probeSurface {
		t.Errorf("Capability 的标识字段不正确：plugin_id=%q integration_mode=%q visibility_surface=%q",
			c.PluginID, c.IntegrationMode, c.VisibilitySurface)
	}
	d := c.Diagnostics
	if d == nil {
		t.Fatal("Capability 应带 Agent_Diagnostic（需求 7.1）")
	}
	if d.Component != kiro.DiagnosticComponent {
		t.Errorf("诊断的 component 应为 Kiro CLI（需求 7.6），实际为 %q", d.Component)
	}
	for _, key := range []string{"installed", "running", "transport", "transport_reachable"} {
		if _, ok := d.Facts[key]; !ok {
			t.Errorf("诊断的 facts 应含 %s（需求 7.7），实际为 %v", key, d.Facts)
		}
	}
	if d.Facts["transport"] != kiro.DiagnosticTransport {
		t.Errorf("facts.transport 应为 acp，实际为 %v", d.Facts["transport"])
	}
	if c.Available {
		if d.State != kiro.DiagStateReady || c.UnavailableReason != "" {
			t.Errorf("Available 为 true 时诊断应为 ready 且没有 UnavailableReason，实际为 %s、%q", d.State, c.UnavailableReason)
		}
		return
	}
	if c.UnavailableReason == "" || c.UnavailableReason != d.Summary {
		t.Errorf("Available 为 false 时 UnavailableReason 应等于 summary（需求 7.9）：%q 与 %q", c.UnavailableReason, d.Summary)
	}
	if !probeTestHasHan(d.Summary) || !probeTestHasHan(d.Detail) {
		t.Errorf("非 ready 诊断应有中文 summary 与 detail（需求 7.8）：%q、%q", d.Summary, d.Detail)
	}
	if !slices.Contains(d.Actions, kiro.DiagActionRecheck) {
		t.Errorf("非 ready 诊断的 actions 应含 recheck（需求 7.8），实际为 %v", d.Actions)
	}
}

// ---- 不经装置构造的 Adapter ----

// probeTestNoConn 是没有 Kiro CLI 的 ConnProvider：Conn 总是失败，Current 总是没有连接。
type probeTestNoConn struct{}

func (probeTestNoConn) Conn(context.Context) (*kiro.Conn, kiro.InitializeResult, error) {
	return nil, kiro.InitializeResult{}, &kiro.UnavailableError{Reason: "测试中没有 Kiro CLI", Err: kiro.ErrSupervisorClosed}
}

func (probeTestNoConn) Current() (*kiro.Conn, kiro.InitializeResult, bool) {
	return nil, kiro.InitializeResult{}, false
}

func (probeTestNoConn) Diagnostic() pluginbridge.Diagnostic { return pluginbridge.Diagnostic{} }

// probeTestDeps 是 probeTestAdapter 的依赖。
type probeTestDeps struct {
	provider     kiro.ConnProvider // nil 时为 probeTestNoConn
	prober       Prober
	clock        kiro.Clock // nil 时为真实时钟
	closeProcess func() error
	config       func(*Config) // 不为 nil 时在 New 之前修改 Config，例如冷启动等待的期限
}

// probeTestAdapter 按 d 构造 Adapter（组装方式与入口相同：ACPClient 与 SessionManager 建在同一个 ConnProvider 上），
// 返回它与插件日志；测试结束时调用 Close。用于装置不提供的 Prober（阻塞的 Prober、真实的 kiro.Supervisor）。
func probeTestAdapter(t *testing.T, d probeTestDeps) (*Adapter, *harnessLogBuf) {
	t.Helper()
	if d.provider == nil {
		d.provider = probeTestNoConn{}
	}
	if d.clock == nil {
		d.clock = kiro.SystemClock()
	}
	logs := &harnessLogBuf{}
	red := redact.New()
	logger := redact.NewLogger(logs, red)
	client := kiro.NewACPClient(d.provider, kiro.ClientOptions{Logger: logger})
	sm := kiro.NewSessionManager(kiro.SessionManagerConfig{Client: client, Logger: logger, Now: d.clock.Now})
	cfg := Config{
		Client:       client,
		Sessions:     sm,
		Prober:       d.prober,
		CloseProcess: d.closeProcess,
		Clock:        d.clock,
		Logger:       logger,
		Redactor:     red,
	}
	if d.config != nil {
		d.config(&cfg)
	}
	a := New(cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), harnessTimeout)
		defer cancel()
		_ = a.Close(ctx)
	})
	return a, logs
}

// probeTestGateProber 是可以阻塞的 Prober：block 之后的 Probe 阻塞到 block 返回的 release 被调用，之前的照常返回 report。
type probeTestGateProber struct {
	mu     sync.Mutex
	report kiro.DiagnosticReport
	gate   chan struct{}
	calls  int
}

func (p *probeTestGateProber) Probe() kiro.DiagnosticReport {
	p.mu.Lock()
	p.calls++
	gate, rep := p.gate, harnessCloneReport(p.report)
	p.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return rep
}

// block 让之后的 Probe 阻塞，返回放行它们的函数（可重复调用）。
func (p *probeTestGateProber) block() (release func()) {
	gate := make(chan struct{})
	p.mu.Lock()
	p.gate = gate
	p.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(gate) }) }
}

// count 返回 Probe 的调用次数。
func (p *probeTestGateProber) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// probeTestResult 是一次 Adapter.Probe 的结果。
type probeTestResult struct {
	capability pluginbridge.Capability
	err        error
}

// probeTestProbeAsync 在后台调用 a.Probe，结果从返回的 channel 取得。
func probeTestProbeAsync(a *Adapter) <-chan probeTestResult {
	ch := make(chan probeTestResult, 1)
	go func() {
		c, err := a.Probe(context.Background())
		ch <- probeTestResult{c, err}
	}()
	return ch
}

// probeTestAwaitTimers 等待 clock 上至少有 n 个待触发的计时器；超过 harnessTimeout 时测试失败。
func probeTestAwaitTimers(t *testing.T, clock *kiro.ManualClock, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harnessTimeout)
	defer cancel()
	if err := clock.WaitPending(ctx, n); err != nil {
		t.Fatalf("等待 %d 个计时器建立超时，实际为 %v", n, clock.Pending())
	}
}

// probeTestNotReady 确认 ch 在短时间内没有结果（期限到达之前不应返回）。
func probeTestNotReady[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("%s不应在期限到达之前返回，实际返回了 %+v", what, v)
	case <-time.After(20 * time.Millisecond):
	}
}

// probeTestReceive 从 ch 取得结果；超过 harnessTimeout 时测试失败。
func probeTestReceive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(harnessTimeout):
		t.Fatalf("等待%s超时", what)
	}
	var zero T
	return zero
}

// ---- 测试 ----

// 覆盖：需求 2.9、7.10（用 gopkg.in/yaml.v3 解析 Manifest：Probe 的能力标志与 capabilities 逐项一致，未声明的标志为
// false，且不随诊断状态变化；IntegrationMode 为 protocol-native；不实现的 readStatus、subscribePlugin 与
// openManagedTerminal 声明为 false）
func TestProbeCapabilitiesMatchManifest(t *testing.T) {
	m := probeTestReadManifest(t)
	if len(m.Capabilities) == 0 {
		t.Fatal("pluginbridge-plugin.yaml 应声明 capabilities")
	}
	if m.ID != PluginID || m.IntegrationMode != string(pluginbridge.IntegrationModeProtocolNative) {
		t.Fatalf("Manifest 的 id 与 integration_mode 应为 kiro 与 protocol-native，实际为 %q、%q", m.ID, m.IntegrationMode)
	}
	// 启动中的快照会让 probe 等待 Kiro CLI 就绪（D12），这里把等待缩短到 1 毫秒。
	h := harnessNew(t, nil, harnessNotStarted(), harnessConfig(func(c *Config) { c.ProbeColdStartWait = time.Millisecond }))
	reports := map[string]kiro.DiagnosticReport{
		"ready": harnessReadyReport(),
		"未安装":   harnessReport(kiro.DiagnosticInput{LocateErr: &kiro.LocateError{Code: kiro.LocateProgramNotFound}}),
		"启动中":   harnessReport(kiro.DiagnosticInput{Version: harnessKiroVersion, Phase: kiro.ProcessStarting}),
	}
	for name, rep := range reports {
		h.prober.set(rep)
		c, err := h.a.Probe(h.reqCtx())
		if err != nil {
			t.Fatalf("%s：probe 返回错误：%v", name, err)
		}
		if c.PluginID != m.ID || string(c.IntegrationMode) != m.IntegrationMode {
			t.Errorf("%s：plugin_id 与 integration_mode 应与 Manifest 一致，实际为 %q、%q", name, c.PluginID, c.IntegrationMode)
		}
		flags := probeTestWireFlags(t, c)
		for key, want := range m.Capabilities {
			got, ok := flags[key]
			switch {
			case !ok:
				t.Errorf("%s：Manifest 声明的 %s 不是 Capability 的能力标志", name, key)
			case got != want:
				t.Errorf("%s：能力标志 %s 为 %v，Manifest 声明为 %v", name, key, got, want)
			}
		}
		for key, got := range flags {
			if _, declared := m.Capabilities[key]; !declared && got {
				t.Errorf("%s：能力标志 %s 为 true，但 Manifest 没有声明（未声明即为 false）", name, key)
			}
		}
		for _, key := range []string{"can_read_status", "can_plugin_wide_watch", "can_open_managed_terminal"} {
			if flags[key] {
				t.Errorf("%s：插件不实现对应方法，%s 应为 false", name, key)
			}
		}
	}
}

// 覆盖：需求 2.10（插件版本常量与 Manifest、package.json 的 version 相同，package.json 的 id 为 kiro）
func TestProbeVersionMatchesManifestAndPackage(t *testing.T) {
	m := probeTestReadManifest(t)
	var pkg struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(probeTestRepoFile(t, "package.json"), &pkg); err != nil {
		t.Fatalf("解析 package.json 失败：%v", err)
	}
	if m.Version != PluginVersion || pkg.Version != PluginVersion {
		t.Errorf("PluginVersion 为 %q，Manifest 为 %q，package.json 为 %q，三者应相同", PluginVersion, m.Version, pkg.Version)
	}
	if pkg.ID != PluginID {
		t.Errorf("package.json 的 id 应为 %s，实际为 %q", PluginID, pkg.ID)
	}
}

// 覆盖：需求 7.1、7.2、7.3、7.6、7.7、7.8、7.9、7.11、7.14，D12（probe 原样上报诊断快照：ready 时 Available 为 true；
// 未安装、覆盖变量无效、启动失败后重试与需要登录时立即返回，只读一次快照；启动中与等待确认连接时先等待 Kiro CLI 就绪，
// 期限内没有就绪则在期限处再读一次快照后返回 connecting；都成功返回，Available 为 false 时 UnavailableReason 等于
// summary；probe 不自己启动 Kiro CLI，不发 ACP 请求。装置的假 Prober 没有实现 StartInProgress，进程不在运行的
// connecting 快照按退避处理）
func TestProbeDiagnosticSnapshot(t *testing.T) {
	// 冷启动等待缩短到 50 毫秒（默认 5 秒），等待的细节见 probe_coldstart_test.go。
	const wait = 50 * time.Millisecond
	h := harnessNew(t, nil, harnessNotStarted(), harnessConfig(func(c *Config) { c.ProbeColdStartWait = wait }))
	allCaps := kiro.RequiredCapabilities{LoadSession: true, SessionList: true, SessionClose: true}
	cases := []struct {
		name        string
		report      kiro.DiagnosticReport
		state, code string
		waits       bool // 快照处在启动阶段，probe 应先等待
	}{
		{"ready", harnessReadyReport(), kiro.DiagStateReady, kiro.DiagCodeReady, false},
		{"未安装", harnessReport(kiro.DiagnosticInput{LocateErr: &kiro.LocateError{Code: kiro.LocateProgramNotFound}}),
			kiro.DiagStateNotInstalled, kiro.DiagCodeProgramNotFound, false},
		{"覆盖变量无效", harnessReport(kiro.DiagnosticInput{LocateErr: &kiro.LocateError{Code: kiro.LocateLocationInvalid}}),
			kiro.DiagStateNotInstalled, kiro.DiagCodeLocationInvalid, false},
		{"启动中", harnessReport(kiro.DiagnosticInput{Version: harnessKiroVersion, Phase: kiro.ProcessStarting}),
			kiro.DiagStateConnecting, kiro.DiagCodeRuntimeConnecting, true},
		{"等待确认连接", harnessReport(kiro.DiagnosticInput{Version: harnessKiroVersion, Phase: kiro.ProcessInitialized,
			Capabilities: allCaps}), kiro.DiagStateConnecting, kiro.DiagCodeRuntimeConnecting, true},
		{"启动失败后重试", harnessReport(kiro.DiagnosticInput{Version: harnessKiroVersion, StartFailures: 1,
			LastStartFailure: kiro.StartFailureExited}), kiro.DiagStateConnecting, kiro.DiagCodeRuntimeConnecting, false},
		{"需要登录", harnessReport(kiro.DiagnosticInput{Version: harnessKiroVersion, Phase: kiro.ProcessInitialized,
			Capabilities: allCaps, AuthRequired: true}), kiro.DiagStateNeedsConfiguration, kiro.DiagCodeAuthRequired, false},
	}
	mark := h.mark()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h.prober.set(c.report)
			before := h.prober.count()
			start := time.Now()
			capability, err := h.a.Probe(h.reqCtx())
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("probe 应总是成功响应（需求 7.11），实际返回错误：%v", err)
			}
			switch n := h.prober.count() - before; {
			case c.waits && (n < 2 || elapsed < wait):
				t.Errorf("启动中的快照应让 probe 等待 %v（D12），并在期限处再读一次快照，实际读了 %d 次、耗时 %v", wait, n, elapsed)
			case !c.waits && n != 1:
				t.Errorf("不处在启动阶段时 probe 应只读一次诊断快照并立即返回，实际 %d 次", n)
			}
			d := capability.Diagnostics
			if d == nil || d.State != c.state || d.Code != c.code {
				t.Fatalf("诊断应为 %s/%s，实际为 %+v", c.state, c.code, d)
			}
			if !reflect.DeepEqual(*d, c.report.Diagnostic) {
				t.Errorf("Diagnostics 应原样取自诊断快照：\n实际 %+v\n应为 %+v", *d, c.report.Diagnostic)
			}
			if capability.Available != c.report.Available || capability.UnavailableReason != c.report.UnavailableReason {
				t.Errorf("Available 与 UnavailableReason 应原样取自诊断快照，实际为 %v、%q", capability.Available, capability.UnavailableReason)
			}
			probeTestCheckDiagnostic(t, capability)
		})
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Errorf("probe 不应向 Kiro CLI 发请求，Fake 收到了 %s", reqs[0].Method)
	}
	if n := h.log().Count(kiro.MethodInitialize); n != 0 {
		t.Errorf("probe 不应自己启动 Kiro CLI（启动由 Prober 在后台完成），Fake 收到了 %d 次 initialize", n)
	}
	if _, ok := h.client.Initialized(); ok {
		t.Error("probe 只读取 Prober 的诊断快照，不应经 ACP 客户端启动或初始化 Kiro CLI")
	}
}

// 覆盖：需求 7.11、3.5、3.3、3.4（以真实的 kiro.Supervisor 为 Prober：找不到 kiro-cli 或覆盖变量无效时 probe 仍成功
// 返回，Available 为 false 并给出 not_installed 诊断；每次 probe 都重新查找；discover 的 Verified 为 false 并说明原因）
func TestProbeSupervisorNotInstalled(t *testing.T) {
	cases := []struct {
		name     string
		override string
		code     string
		actions  []string
	}{
		{"所有位置都找不到", "", kiro.DiagCodeProgramNotFound, []string{kiro.DiagActionOpenDownload, kiro.DiagActionRecheck}},
		{"覆盖变量指向的文件不存在", "/opt/probe-test/missing/kiro-cli", kiro.DiagCodeLocationInvalid,
			[]string{kiro.DiagActionLocateAgent, kiro.DiagActionRecheck}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var lookups atomic.Int32
			red := redact.New()
			logger := redact.NewLogger(&harnessLogBuf{}, red)
			loc := kiro.NewLocator(kiro.LocatorConfig{
				GOOS: "linux",
				Getenv: func(key string) string {
					if key == kiro.EnvKiroCLI {
						lookups.Add(1)
						return c.override
					}
					return ""
				},
				Stat:     func(string) (fs.FileInfo, error) { return nil, fs.ErrNotExist },
				Redactor: red,
				Logger:   logger,
			})
			sup := kiro.NewSupervisor(kiro.SupervisorConfig{Locator: loc, ClientVersion: PluginVersion, Logger: logger, Redactor: red})
			a, _ := probeTestAdapter(t, probeTestDeps{provider: sup, prober: sup, closeProcess: sup.Close})

			var last pluginbridge.Capability
			var seen int32
			for i := 1; i <= 2; i++ {
				capability, err := a.Probe(context.Background())
				if err != nil {
					t.Fatalf("Kiro CLI 未安装时 probe 应成功返回（需求 7.11），实际返回错误：%v", err)
				}
				d := capability.Diagnostics
				if capability.Available || d == nil || d.State != kiro.DiagStateNotInstalled || d.Code != c.code || !slices.Equal(d.Actions, c.actions) {
					t.Fatalf("第 %d 次 probe 应报告 not_installed/%s、actions %v 且 Available 为 false，实际为 %v、%+v", i, c.code, c.actions, capability.Available, d)
				}
				if !strings.Contains(d.Detail, kiro.EnvKiroCLI) {
					t.Errorf("detail 应说明环境变量 %s（需求 3.3、3.4）：%q", kiro.EnvKiroCLI, d.Detail)
				}
				probeTestCheckDiagnostic(t, capability)
				n := lookups.Load()
				if n <= seen {
					t.Fatalf("第 %d 次 probe 应重新查找 kiro-cli（需求 3.5），读取 %s 的次数没有增加（%d）", i, kiro.EnvKiroCLI, n)
				}
				seen, last = n, capability
			}
			if _, _, ok := sup.Current(); ok {
				t.Error("未找到 kiro-cli 时不应启动进程")
			}

			res, err := a.Discover(context.Background())
			if err != nil {
				t.Fatalf("discover 返回错误：%v", err)
			}
			if res.Verified || !strings.Contains(res.Detail, last.Diagnostics.Summary) {
				t.Errorf("未找到 kiro-cli 时 discover 的 Verified 应为 false，Detail 应说明原因“%s”，实际为 %v、%q",
					last.Diagnostics.Summary, res.Verified, res.Detail)
			}
		})
	}
}

// 覆盖：需求 7.1、7.8、7.9（Prober 阻塞时 probe 不提前返回，在 10 秒的期限到达时返回 unavailable 的诊断，版本与 facts
// 取最近一次的快照；Prober 仍阻塞时之后的 probe 共用进行中的调用，不再调用 Prober；Prober 恢复后照常返回其快照）
func TestProbeTimeout(t *testing.T) {
	clock := kiro.NewManualClock(time.Time{})
	p := &probeTestGateProber{report: harnessReadyReport()}
	a, logs := probeTestAdapter(t, probeTestDeps{prober: p, clock: clock})

	if c, err := a.Probe(context.Background()); err != nil || !c.Available {
		t.Fatalf("Prober 正常时 probe 应返回其快照（ready），实际为 %v、%v", c.Available, err)
	}

	release := p.block()
	t.Cleanup(release)
	first := probeTestProbeAsync(a)
	probeTestAwaitTimers(t, clock, 1)
	if pending := clock.Pending(); len(pending) != 1 || pending[0] != DefaultProbeTimeout {
		t.Fatalf("probe 应在注入的时钟上设置 10 秒的期限，实际待触发的计时器为 %v", pending)
	}
	clock.Advance(DefaultProbeTimeout - time.Millisecond)
	probeTestNotReady(t, first, "Prober 阻塞时 probe ")
	clock.Advance(time.Millisecond)
	r := probeTestReceive(t, first, "期限到达后 probe 返回")
	if r.err != nil {
		t.Fatalf("Prober 超时时 probe 仍应成功返回，实际返回错误：%v", r.err)
	}
	d := r.capability.Diagnostics
	if r.capability.Available || d == nil || d.State != kiro.DiagStateUnavailable || d.Code != kiro.DiagCodeRuntimeUnavailable {
		t.Fatalf("Prober 超时时应报告 unavailable/runtime_unavailable 且 Available 为 false，实际为 %v、%+v", r.capability.Available, d)
	}
	if r.capability.UnavailableReason != probeTimeoutSummary || !strings.Contains(d.Detail, "10 秒") {
		t.Errorf("超时的诊断应说明 10 秒内没有取得状态：%q、%q", r.capability.UnavailableReason, d.Detail)
	}
	if d.ActualVersion != harnessKiroVersion || d.Facts["installed"] != true || d.Facts["transport_reachable"] != false {
		t.Errorf("超时的诊断应沿用最近一次快照的版本与 installed，transport_reachable 为 false，实际为 %q、%v", d.ActualVersion, d.Facts)
	}
	probeTestCheckDiagnostic(t, r.capability)
	if !slices.ContainsFunc(logs.lines(), func(line string) bool { return strings.Contains(line, string(probeMsgTimeout)) }) {
		t.Errorf("Prober 超时时应记录中文日志，实际日志为 %q", logs.lines())
	}

	second := probeTestProbeAsync(a)
	probeTestAwaitTimers(t, clock, 1)
	clock.Advance(DefaultProbeTimeout)
	if r := probeTestReceive(t, second, "第二次 probe 返回"); r.err != nil || r.capability.Available {
		t.Fatalf("Prober 仍阻塞时 probe 应在期限到达时返回不可用，实际为 %v、%v", r.capability.Available, r.err)
	}
	if n := p.count(); n != 2 {
		t.Errorf("Prober 仍阻塞时之后的 probe 应加入进行中的调用，Prober 应共调用 2 次，实际 %d 次", n)
	}

	release()
	if c, err := a.Probe(context.Background()); err != nil || !c.Available {
		t.Errorf("Prober 恢复后 probe 应照常返回其快照（ready），实际为 %v、%v", c.Available, err)
	}
}

// 覆盖：需求 7.12（discover 返回 Plugin_ID、Surface、Endpoint 与中文 Detail；只在当前 Kiro_ACP_Process 已返回
// Initialize_Result 时 Verified 为 true，进程意外退出后恢复为 false；discover 不启动进程）
func TestProbeDiscoverVerified(t *testing.T) {
	h := harnessNew(t, harnessSessionScenario(probeTestSession), harnessNotStarted())
	discover := func(stage string, verified bool) pluginbridge.DiscoveryResult {
		t.Helper()
		res, err := h.a.Discover(h.reqCtx())
		if err != nil {
			t.Fatalf("%s：discover 返回错误：%v", stage, err)
		}
		if res.PluginID != PluginID || res.Surface == "" || res.Endpoint == "" || !probeTestHasHan(res.Detail) {
			t.Errorf("%s：discover 应返回 Plugin_ID、Surface、Endpoint 与中文 Detail，实际为 %+v", stage, res)
		}
		if res.Verified != verified {
			t.Errorf("%s：Verified 应为 %v，实际为 %v（%s）", stage, verified, res.Verified, res.Detail)
		}
		return res
	}

	discover("启动之前", false)
	if _, ok := h.client.Initialized(); ok || h.log().Count(kiro.MethodInitialize) != 0 {
		t.Fatal("discover 不应启动 Kiro CLI")
	}

	if _, err := h.client.EnsureStarted(h.reqCtx()); err != nil {
		t.Fatalf("启动 Fake 实例失败：%v", err)
	}
	res := discover("收到 Initialize_Result 之后", true)
	if !strings.Contains(res.Detail, harnessKiroVersion) {
		t.Errorf("已初始化时 Detail 应给出 Kiro CLI 版本：%q", res.Detail)
	}
	if c, err := h.a.Probe(h.reqCtx()); err != nil || c.VisibilitySurface != res.Surface {
		t.Errorf("discover 的 Surface 应与 probe 的 VisibilitySurface 一致：%q 与 %q（%v）", res.Surface, c.VisibilitySurface, err)
	}

	h.crash()
	discover("进程意外退出之后", false)
}
