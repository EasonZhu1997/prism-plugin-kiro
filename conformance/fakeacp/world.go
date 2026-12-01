package fakeacp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
)

// World 是多个 Fake 实例共享的环境，相当于一台装有 kiro-cli 的机器：会话存储、会话占用、
// 登录状态、闸门与记录都在这里。进程内测试用 NewWorld 创建，用 Spawn 启动实例。
type World struct {
	sc  *Scenario
	cat CatalogSpec

	mu           sync.Mutex
	sessions     map[string]*session
	insts        []*instance
	nextPID      int
	nextProc     int
	authState    string
	authFailures int
	faultHits    []int
	ruleHits     []int
	queuePos     int
	gates        map[string]chan struct{}
	gateDir      string

	rec *recorder
}

// session 是存储中的一个会话。
type session struct {
	id, cwd, title, source string
	createdAt, updatedAt   time.Time
	listStatus             string
	deleted                bool

	mode, model, effort, autopilot                             string
	memoryReflection, sessionToolsMessaging, contentCollection string

	rows      []*row
	turnCount int
	running   *liveTurnState
	holder    *holder
}

// holder 是会话占用的持有方：本 World 中的实例，或场景声明的其他客户端。
type holder struct {
	inst *instance
	name string
	pid  int
}

func (h *holder) clientName() string {
	if h.inst != nil {
		return h.inst.clientNameOr("kiro-cli")
	}
	return h.name
}

func (h *holder) processID() int {
	if h.inst != nil {
		return h.inst.pid
	}
	return h.pid
}

// worldOptions 是创建 World 的内部选项。
type worldOptions struct {
	recordDir    string
	gateDir      string
	keepInMemory bool
}

// NewWorld 按场景创建进程内使用的 World。sc 为 nil 时使用默认场景。
func NewWorld(sc *Scenario) (*World, error) {
	return newWorld(sc, worldOptions{keepInMemory: true, recordDir: scenarioField(sc, func(s *Scenario) string { return s.RecordDir }),
		gateDir: scenarioField(sc, func(s *Scenario) string { return s.GateDir })})
}

// MustWorld 与 NewWorld 相同，场景无效时 panic，便于测试。
func MustWorld(sc *Scenario) *World {
	w, err := NewWorld(sc)
	if err != nil {
		panic(err)
	}
	return w
}

func scenarioField(sc *Scenario, f func(*Scenario) string) string {
	if sc == nil {
		return ""
	}
	return f(sc)
}

func newWorld(sc *Scenario, opts worldOptions) (*World, error) {
	if sc == nil {
		sc = &Scenario{}
	}
	if err := sc.Validate(); err != nil {
		return nil, err
	}
	rec, err := newRecorder(opts.recordDir, opts.keepInMemory)
	if err != nil {
		return nil, err
	}
	w := &World{
		sc:        sc,
		cat:       sc.catalog(),
		sessions:  map[string]*session{},
		nextPID:   40000,
		authState: nonEmpty(sc.Auth.State, AuthSignedIn),
		faultHits: make([]int, len(sc.Faults)),
		ruleHits:  make([]int, len(sc.Prompt.Rules)),
		gates:     map[string]chan struct{}{},
		gateDir:   opts.gateDir,
		rec:       rec,
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, spec := range sc.Sessions {
		s := w.newSessionState(spec.SessionID, spec.Cwd)
		s.title = spec.Title
		s.source = nonEmpty(spec.Source, "local")
		s.listStatus = nonEmpty(spec.Status, "idle")
		s.createdAt = base.Add(time.Duration(i) * time.Minute)
		if spec.CreatedAt != "" {
			s.createdAt, _ = parseTime(spec.CreatedAt)
		}
		s.updatedAt = s.createdAt
		if spec.UpdatedAt != "" {
			s.updatedAt, _ = parseTime(spec.UpdatedAt)
		}
		if spec.Mode != "" {
			s.mode = spec.Mode
		}
		if spec.Model != "" {
			s.model = spec.Model
			s.effort = w.cat.defaultEffort(s.model)
		}
		if spec.EffortLevel != "" {
			s.effort = spec.EffortLevel
		}
		if spec.Autopilot != "" {
			s.autopilot = spec.Autopilot
		}
		at := s.createdAt
		for _, t := range spec.Turns {
			s.seedTurn(t, at, false)
			at = at.Add(time.Minute)
		}
		if spec.RunningTurn != nil {
			s.running = s.seedTurn(*spec.RunningTurn, at, true)
		}
		if spec.HeldBy != nil {
			s.holder = &holder{name: nonEmpty(spec.HeldBy.Name, defaultHolder), pid: spec.HeldBy.PID}
			if s.holder.pid == 0 {
				s.holder.pid = defaultHolderPID
			}
		}
		w.sessions[s.id] = s
	}
	return w, nil
}

// newSessionState 创建一个带默认选择与元数据行的会话（未加入存储）。
func (w *World) newSessionState(id, cwd string) *session {
	s := &session{
		id:                    id,
		cwd:                   cwd,
		source:                "local",
		listStatus:            "idle",
		mode:                  w.cat.DefaultMode,
		model:                 w.cat.DefaultModel,
		autopilot:             w.cat.DefaultAutopilot,
		memoryReflection:      "off",
		sessionToolsMessaging: "off",
		contentCollection:     "enabled",
	}
	s.effort = w.cat.defaultEffort(s.model)
	s.appendRow(&row{id: "context_snapshot_" + newUUID(), turn: -1})
	return s
}

// Scenario 返回 World 使用的场景。
func (w *World) Scenario() *Scenario { return w.sc }

// Spawn 在进程内启动一个 Fake 实例，相当于以 args 为参数启动一次 kiro-cli（例如 "acp", "--agent-engine=v3"）。
func (w *World) Spawn(args ...string) *Process {
	w.mu.Lock()
	w.nextPID++
	w.nextProc++
	pid, name := w.nextPID, fmt.Sprintf("p%d", w.nextProc)
	w.mu.Unlock()
	return spawnInProcess(w, name, pid, args)
}

// Processes 返回本 World 启动过的全部进程内实例。
func (w *World) Processes() []*Process {
	w.mu.Lock()
	defer w.mu.Unlock()
	var list []*Process
	for _, in := range w.insts {
		if in.proc != nil {
			list = append(list, in.proc)
		}
	}
	return list
}

// Log 返回截至目前的全部记录（进程内 World 才保留记录）。
func (w *World) Log() *Log { return w.rec.snapshot() }

// WaitLog 等待记录满足 cond，返回满足时的快照；ctx 结束时返回最后一次快照与 ctx 的错误。
func (w *World) WaitLog(ctx context.Context, cond func(*Log) bool) (*Log, error) {
	for {
		log, changed := w.rec.snapshotWithSignal()
		if cond(log) {
			return log, nil
		}
		select {
		case <-ctx.Done():
			return log, ctx.Err()
		case <-changed:
		}
	}
}

// OpenGate 打开名为 name 的闸门，等待它的 gate 步骤随即继续；之后到达的 gate 步骤也不再等待。
func (w *World) OpenGate(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	ch, ok := w.gates[name]
	if !ok {
		ch = make(chan struct{})
		w.gates[name] = ch
	}
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (w *World) gate(name string) chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	ch, ok := w.gates[name]
	if !ok {
		ch = make(chan struct{})
		w.gates[name] = ch
	}
	return ch
}

// waitGate 等待闸门打开：进程内由 OpenGate 打开，可执行入口另外每 20 毫秒检查闸门目录中的同名文件。
func (w *World) waitGate(ctx context.Context, cancel <-chan struct{}, name string) error {
	ch := w.gate(name)
	var tick <-chan time.Time
	if w.gateDir != "" {
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		tick = t.C
	}
	for {
		if w.gateDir != "" {
			if _, err := os.Stat(filepath.Join(w.gateDir, name)); err == nil {
				return nil
			}
		}
		select {
		case <-ch:
			return nil
		case <-cancel:
			return errCancelled
		case <-ctx.Done():
			return ctx.Err()
		case <-tick:
		}
	}
}

// SetAuth 改变登录状态（signedIn、signedOut、tokenInvalid 或 refreshFailed），模拟用户登录或令牌失效。
func (w *World) SetAuth(state string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.authState = state
	w.authFailures = 0
}

// HoldSession 让名为 name 的其他客户端持有会话的占用（替换现有持有方）。
func (w *World) HoldSession(sessionID, name string, pid int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.sessions[sessionID]
	if s == nil || s.deleted {
		return fmt.Errorf("会话 %s 不存在", sessionID)
	}
	s.holder = &holder{name: nonEmpty(name, defaultHolder), pid: pid}
	if s.holder.pid == 0 {
		s.holder.pid = defaultHolderPID
	}
	return nil
}

// ReleaseHold 释放其他客户端持有的占用（本 World 实例持有的占用不受影响）。
func (w *World) ReleaseHold(sessionID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s := w.sessions[sessionID]; s != nil && s.holder != nil && s.holder.inst == nil {
		s.holder = nil
	}
}

// SessionInfo 是会话在存储中的当前状态，供测试断言。
type SessionInfo struct {
	SessionID   string
	Cwd         string
	Title       string
	Source      string
	Deleted     bool
	Mode        string
	Model       string
	EffortLevel string
	Autopilot   string
	// UpdatedAt 为 RFC 3339 时间。
	UpdatedAt string
	// Turns 是正文中的 Turn 数（含进行中的）；UserMessages 是各 Turn 用户消息的文本。
	Turns        int
	UserMessages []string
	// LeaseHolder 是占用持有方的 clientInfo 名称，没有持有方时为空；HeldByProcess 是持有占用的实例名（其他客户端时为空）。
	LeaseHolder   string
	HeldByProcess string
	// OpenIn 是打开了该会话的实例名。
	OpenIn []string
	// Running 表示有尚未结束的 Turn。
	Running bool
}

// Session 返回会话的当前状态。
func (w *World) Session(sessionID string) (SessionInfo, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.sessions[sessionID]
	if s == nil {
		return SessionInfo{}, false
	}
	return w.infoLocked(s), true
}

// Sessions 返回全部会话（含已删除的）的当前状态，按 sessionId 排序。
func (w *World) Sessions() []SessionInfo {
	w.mu.Lock()
	defer w.mu.Unlock()
	var list []SessionInfo
	for _, id := range sortedKeys(w.sessions) {
		list = append(list, w.infoLocked(w.sessions[id]))
	}
	return list
}

func (w *World) infoLocked(s *session) SessionInfo {
	info := SessionInfo{
		SessionID: s.id, Cwd: s.cwd, Title: s.title, Source: s.source, Deleted: s.deleted,
		Mode: s.mode, Model: s.model, EffortLevel: s.effort, Autopilot: s.autopilot,
		UpdatedAt: timestamp(s.updatedAt), Turns: s.turnCount, Running: s.running != nil,
	}
	for _, r := range s.rows {
		if !r.first {
			continue
		}
		var texts []string
		for _, u := range r.updates {
			if c, ok := u["content"].(obj); ok && c["type"] == "text" {
				texts = append(texts, fmt.Sprint(c["text"]))
			}
		}
		info.UserMessages = append(info.UserMessages, strings.Join(texts, ""))
	}
	if s.holder != nil {
		info.LeaseHolder = s.holder.clientName()
		if s.holder.inst != nil {
			info.HeldByProcess = s.holder.inst.name
		}
	}
	for _, in := range w.insts {
		if in.loaded[s.id] {
			info.OpenIn = append(info.OpenIn, in.name)
		}
	}
	return info
}

// OpenSessions 返回此刻在任一实例中打开着的会话（按 sessionId 排序）。
func (w *World) OpenSessions() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	set := map[string]bool{}
	for _, in := range w.insts {
		for id := range in.loaded {
			set[id] = true
		}
	}
	return sortedKeys(set)
}

// openSessionLocked 把会话加入实例的已打开集合；会话没有持有方时由该实例取得占用。
func (w *World) openSessionLocked(in *instance, s *session, via string) (acquired bool) {
	again := in.loaded[s.id]
	in.loaded[s.id] = true
	note := ""
	switch {
	case s.holder == nil:
		s.holder = &holder{inst: in}
		acquired = true
		note = "取得占用"
	case s.holder.inst == in:
		acquired = true
		note = "已持有占用"
	default:
		note = "未取得占用（持有方：" + s.holder.clientName() + "）"
	}
	if again {
		note += "；重复打开"
	}
	w.rec.add(Record{Proc: in.name, Kind: KindOpen, Method: via, SessionID: s.id, Note: note})
	return acquired
}

// closeSessionLocked 把会话移出实例的已打开集合，并释放该实例持有的占用。
func (w *World) closeSessionLocked(in *instance, s *session, via, note string) {
	if !in.loaded[s.id] {
		return
	}
	delete(in.loaded, s.id)
	if s.holder != nil && s.holder.inst == in {
		s.holder = nil
	}
	w.rec.add(Record{Proc: in.name, Kind: KindClose, Method: via, SessionID: s.id, Note: note})
}

// releaseInstanceLocked 在实例退出时关闭它打开的全部会话并释放占用；进行中的 Turn 留在正文中，
// 之后的加载会看到合成收尾。
func (w *World) releaseInstanceLocked(in *instance) {
	for _, id := range sortedKeys(in.loaded) {
		if s := w.sessions[id]; s != nil {
			w.closeSessionLocked(in, s, "", "进程退出")
		} else {
			delete(in.loaded, id)
		}
	}
	for _, s := range w.sessions {
		if s.holder != nil && s.holder.inst == in {
			s.holder = nil
		}
		if s.running != nil && s.running.owner == in {
			s.running.owner = nil
		}
	}
}

// lookupLocked 返回未删除的会话。
func (w *World) lookupLocked(id string) *session {
	s := w.sessions[id]
	if s == nil || s.deleted {
		return nil
	}
	return s
}

// matchFault 返回第一条匹配且仍有剩余次数的异常规则。
func (w *World) matchFault(method string, params json.RawMessage) *Fault {
	if len(w.sc.Faults) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(params, &fields)
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := range w.sc.Faults {
		f := &w.sc.Faults[i]
		if f.Method != "*" && f.Method != method {
			continue
		}
		if f.SessionID != "" {
			var sid string
			_ = json.Unmarshal(fields["sessionId"], &sid)
			if sid != f.SessionID {
				continue
			}
		}
		if !matchParams(f.Match, fields) {
			continue
		}
		w.faultHits[i]++
		hit := w.faultHits[i]
		if hit <= f.Skip {
			continue
		}
		if f.Times > 0 && hit > f.Skip+f.Times {
			continue
		}
		copied := *f
		return &copied
	}
	return nil
}

func matchParams(want map[string]json.RawMessage, got map[string]json.RawMessage) bool {
	for k, v := range want {
		g, ok := got[k]
		if !ok || !jsonEqual(v, g) {
			return false
		}
	}
	return true
}

func jsonEqual(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// authError 按登录状态返回认证错误；已登录或该方法不受影响时返回 nil。
func (w *World) authError(method string) *rpcError {
	w.mu.Lock()
	defer w.mu.Unlock()
	state := w.authState
	if state == AuthSignedIn || state == "" {
		return nil
	}
	if len(w.sc.Auth.Methods) > 0 && !contains(w.sc.Auth.Methods, method) {
		return nil
	}
	w.authFailures++
	if w.sc.Auth.RecoverAfter > 0 && w.authFailures >= w.sc.Auth.RecoverAfter {
		w.authState = AuthSignedIn
	}
	switch state {
	case AuthTokenInvalid:
		return presetError(&ErrorSpec{Preset: PresetTokenInvalid})
	case AuthRefreshFailed:
		return presetError(&ErrorSpec{Preset: PresetRefreshFailed})
	default:
		return presetError(&ErrorSpec{Preset: PresetSignInRequired})
	}
}

// builtinTurn 是没有任何脚本时的默认 Turn：两段回复后以 end_turn 结束。
var builtinTurn = TurnSpec{Steps: []Step{{Type: StepMessage, Text: "好的，已收到。", Chunks: 2}}}

// pickTurn 为一次 prompt 选择脚本：Rules、Queue、Default，最后是内置默认。
func (w *World) pickTurn(sessionID, text string) TurnSpec {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, r := range w.sc.Prompt.Rules {
		if r.TextContains != "" && !strings.Contains(text, r.TextContains) {
			continue
		}
		if r.SessionID != "" && r.SessionID != sessionID {
			continue
		}
		if r.Times > 0 && w.ruleHits[i] >= r.Times {
			continue
		}
		w.ruleHits[i]++
		return r.Turn
	}
	if w.queuePos < len(w.sc.Prompt.Queue) {
		t := w.sc.Prompt.Queue[w.queuePos]
		w.queuePos++
		return t
	}
	if w.sc.Prompt.Default != nil {
		return *w.sc.Prompt.Default
	}
	return builtinTurn
}

// listEntriesLocked 返回 session/list 的条目（按 updatedAt 从新到旧），status 取本实例观察到的值。
func (w *World) listEntriesLocked(in *instance, cwd, source string) []any {
	var list []*session
	for _, s := range w.sessions {
		if s.deleted {
			continue
		}
		if cwd != "" && s.cwd != cwd {
			continue
		}
		if source != "" && source != "all" && s.source != source {
			continue
		}
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].updatedAt.Equal(list[j].updatedAt) {
			return list[i].updatedAt.After(list[j].updatedAt)
		}
		return list[i].id < list[j].id
	})
	entries := make([]any, 0, len(list))
	for _, s := range list {
		status := s.listStatus
		if st, ok := in.status[s.id]; ok {
			status = st
		}
		target := "local"
		if s.source == "remote" {
			target = "cloud-sandbox"
		}
		entries = append(entries, obj{
			"_meta": obj{"kiro": obj{
				"agentMode": s.mode, "createdAt": timestamp(s.createdAt), "executionTarget": obj{"kind": target},
				"sessionRelationships": obj{}, "source": s.source, "status": status, "workflows": obj{"enabled": false},
			}},
			"cwd": s.cwd, "sessionId": s.id, "title": s.title, "updatedAt": timestamp(s.updatedAt),
		})
	}
	return entries
}

var errCancelled = errors.New("Turn 已被取消")
