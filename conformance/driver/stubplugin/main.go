// Command stubplugin 是一致性驱动自测用的桩插件：用 SDK 的 StdioServer 加一个脚本化的桩适配器，经
// PRISM_KIRO_CLI 启动 fake-kiro-cli（acp --agent-engine=v3），按设计文档描述的行为完成驱动验证的每个步骤：
// 会话按需加载、用完以 session/close 关闭，事件带 native_session、session_hint 与 detail_snapshot，
// 并在每次 session/new、session/load、session/close 成功后写 method=<方法> session_id=<会话 ID> 的日志。
//
// 它只服务于 conformance/driver 的测试，不是插件实现：只覆盖驱动走到的路径，不做错误恢复、重启与并发控制。
// 只刷新目录条目或详情的事件（目录变化、重命名）按设计决定 D13 推送：没有已受理的 Turn 时为 session.info，Turn 进行中为
// 带 run_id 与当前回复 text 的 session.updated；回复片段的进度事件按设计决定 D15 合并推送（coalesce.go）。环境变量
// STUB_FAULT 让它故意偏离设计，用来验证驱动能发现问题：
//
//	drop_terminal_event   Turn 结束时不向订阅推送终态事件（waitForRun 照常返回）
//	keep_session_open     Turn 结束后不关闭会话
//	bare_session_updated  刷新事件推送成既无 text 又无 run_id 的 session.updated（D13 之前的形状）
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

// 故障注入（STUB_FAULT）。
const (
	faultDropTerminal = "drop_terminal_event"
	faultKeepOpen     = "keep_session_open"
	faultBareUpdate   = "bare_session_updated"
)

const (
	pluginID    = "kiro"
	replayLimit = 200
)

func main() {
	a := newAdapter(os.Getenv("STUB_FAULT"))
	srv := &pluginbridge.StdioServer{Adapter: a, In: os.Stdin, Out: os.Stdout}
	err := srv.Run(context.Background())
	a.shutdown()
	if err != nil {
		logf("msg=PluginBridge 服务端退出 error=%q", err.Error())
		os.Exit(1)
	}
}

// adapter 是桩适配器。mu 保护全部字段；每会话的 sessLock 串行化该会话的加载、切换、关闭与 Turn 收尾。
type adapter struct {
	fault string

	mu        sync.Mutex
	conn      *acpConn
	version   string
	starting  bool
	initDone  bool
	listOK    bool
	startErr  string
	sessions  map[string]*sess
	locks     map[string]*sync.Mutex
	catalog   *catalog
	drafts    map[string]*draft
	subs      map[string]map[chan pluginbridge.PluginEvent]bool
	replies   map[string]*replyState // 回复进度的合并状态（设计决定 D15，coalesce.go）
	runs      map[string]*run
	lastRun   map[string]string
	approvals map[string]*approval
	nextID    int
	closeOnce sync.Once
}

func newAdapter(fault string) *adapter {
	return &adapter{
		fault: fault, sessions: map[string]*sess{}, locks: map[string]*sync.Mutex{}, drafts: map[string]*draft{},
		subs: map[string]map[chan pluginbridge.PluginEvent]bool{}, replies: map[string]*replyState{}, runs: map[string]*run{},
		lastRun: map[string]string{}, approvals: map[string]*approval{},
	}
}

var (
	_ pluginbridge.RemoteConversationAdapter = (*adapter)(nil)
	_ pluginbridge.DraftOpener               = (*adapter)(nil)
	_ pluginbridge.DraftController           = (*adapter)(nil)
	_ pluginbridge.DraftStarter              = (*adapter)(nil)
	_ pluginbridge.HistoryStreamer           = (*adapter)(nil)
	_ pluginbridge.DetailReader              = (*adapter)(nil)
	_ pluginbridge.SessionController         = (*adapter)(nil)
	_ pluginbridge.ApprovalResolver          = (*adapter)(nil)
)

func (a *adapter) ID() string { return pluginID }

// newIDLocked 返回一个新的标识；调用方必须持有 a.mu。
func (a *adapter) newIDLocked(prefix string) string {
	a.nextID++
	return fmt.Sprintf("%s-%d", prefix, a.nextID)
}

// sessLock 返回会话的操作锁。
func (a *adapter) sessLock(sid string) *sync.Mutex {
	a.mu.Lock()
	defer a.mu.Unlock()
	l := a.locks[sid]
	if l == nil {
		l = &sync.Mutex{}
		a.locks[sid] = l
	}
	return l
}

func (a *adapter) Probe(ctx context.Context) (pluginbridge.Capability, error) {
	a.mu.Lock()
	ready := a.initDone && a.listOK
	if a.conn == nil && !a.starting {
		a.starting = true
		go a.startBackground()
	}
	version, startErr := a.version, a.startErr
	a.mu.Unlock()
	capab := pluginbridge.Capability{
		PluginID: pluginID, NativeVisibleInput: true, NativeVisibleOutput: true, CanAttachSession: true,
		CanStartSessionWithMessage: true, CanOpenDraft: true, CanListSessions: true, CanReadHistory: true,
		CanInterrupt: true, CanApproval: true, CanForwardSync: true, CanReverseSync: true, CanWaitRun: true,
		CanControlSession: true, IntegrationMode: pluginbridge.IntegrationModeProtocolNative, VisibilitySurface: "kiro-cli",
	}
	diag := &pluginbridge.Diagnostic{Component: "Kiro CLI", ActualVersion: version}
	if ready {
		capab.Available = true
		diag.State, diag.Code = "ready", "ready"
		diag.Facts = map[string]any{"installed": true, "running": true, "transport": "acp", "transport_reachable": true}
	} else {
		diag.State, diag.Code = "connecting", "runtime_connecting"
		diag.Summary = "正在启动 Kiro CLI"
		diag.Detail = "插件正在启动 kiro-cli acp 并等待初始化完成，请稍后重新检查。" + startErr
		diag.Actions = []string{"recheck"}
		diag.Facts = map[string]any{"installed": true, "running": true, "transport": "acp", "transport_reachable": false}
		capab.UnavailableReason = diag.Summary
	}
	capab.Diagnostics = diag
	return capab, nil
}

// startBackground 启动 kiro-cli、发送 initialize 并读一次会话列表。
func (a *adapter) startBackground() {
	path := os.Getenv("PRISM_KIRO_CLI")
	version := kiroVersion(path)
	conn, err := startACP(path, a.onNotify, a.onRequest)
	if err != nil {
		a.mu.Lock()
		a.startErr, a.starting = err.Error(), false
		a.mu.Unlock()
		return
	}
	a.mu.Lock()
	a.conn, a.version = conn, version
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err = conn.call(ctx, "initialize", map[string]any{
		"protocolVersion": 1, "clientCapabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "prism-plugin-kiro", "version": "0.1.0-stub"},
	})
	a.mu.Lock()
	a.initDone = err == nil
	a.mu.Unlock()
	if err == nil {
		_, err = a.listAll(ctx)
	}
	a.mu.Lock()
	a.listOK, a.starting = err == nil, false
	if err != nil {
		a.startErr = err.Error()
	}
	a.mu.Unlock()
}

func (a *adapter) Discover(ctx context.Context) (pluginbridge.DiscoveryResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return pluginbridge.DiscoveryResult{
		PluginID: pluginID, Surface: "kiro-cli", Endpoint: "acp", Verified: a.initDone,
		Detail: "桩插件：经 kiro-cli acp 连接 Fake_ACP_Agent", SessionHints: map[string]string{},
	}, nil
}

func (a *adapter) VerifyVisibility(ctx context.Context, session pluginbridge.NativeSession, marker string) (pluginbridge.VisibilityResult, error) {
	return pluginbridge.VisibilityResult{Marker: marker, CheckedAt: time.Now().UTC(), FailureReason: "桩插件不实现可见性校验"}, nil
}

func (a *adapter) Close(ctx context.Context) error {
	a.shutdown()
	return nil
}

// shutdown 取消进行中的 Turn、关闭全部打开的会话并结束 kiro-cli。SDK 调用 Close 时传入的 ctx 已被取消，这里自建期限。
func (a *adapter) shutdown() {
	a.closeOnce.Do(func() {
		a.mu.Lock()
		conn := a.conn
		var active, open []*sess
		for _, s := range a.sessions {
			if s.run != nil {
				active = append(active, s)
			}
			if s.open {
				open = append(open, s)
			}
		}
		a.mu.Unlock()
		if conn == nil {
			return
		}
		for _, s := range active {
			_ = conn.notify("session/cancel", map[string]any{"sessionId": s.id})
		}
		for _, s := range open {
			a.closeSession(s)
		}
		conn.stop(5 * time.Second)
	})
}

// call 以默认期限发出 ACP 请求。
func (a *adapter) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	a.mu.Lock()
	conn := a.conn
	a.mu.Unlock()
	if conn == nil {
		return nil, fmt.Errorf("kiro-cli 尚未启动")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
	defer cancel()
	return conn.call(ctx, method, params)
}

// push 把事件投递给会话的全部订阅（不阻塞）：先推出该会话待推送的回复进度事件，终态事件之后结束合并（设计决定 D15，
// coalesce.go）。回复片段的进度事件经 pushReply 推送。
func (a *adapter) push(sid string, ev pluginbridge.PluginEvent) {
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if ev.ID == "" {
		ev.ID = a.newIDLocked("event")
	}
	a.flushReplyLocked(sid)
	a.deliverLocked(sid, ev)
	switch ev.Type {
	case "run.completed", "run.interrupted", "run.failed":
		a.endReplyLocked(sid)
	}
}

// deliverLocked 把事件交给会话的全部订阅（不阻塞）；调用方必须持有 a.mu。
func (a *adapter) deliverLocked(sid string, ev pluginbridge.PluginEvent) {
	for ch := range a.subs[sid] {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (a *adapter) Subscribe(ctx context.Context, session pluginbridge.NativeSession) (<-chan pluginbridge.PluginEvent, error) {
	sid := session.NativeSessionID
	ch := make(chan pluginbridge.PluginEvent, 1024)
	a.mu.Lock()
	if a.subs[sid] == nil {
		a.subs[sid] = map[chan pluginbridge.PluginEvent]bool{}
	}
	a.subs[sid][ch] = true
	a.mu.Unlock()
	go func() {
		<-ctx.Done()
		a.mu.Lock()
		delete(a.subs[sid], ch)
		a.mu.Unlock()
	}()
	return ch, nil
}
