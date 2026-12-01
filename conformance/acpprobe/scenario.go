package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	errAuthRequired = errors.New("kiro-cli 报告需要认证")
	errQuota        = errors.New("kiro-cli 报告账户用量已达上限")
)

// maxPrompts 是一次探测至多发送的 prompt 数，与用户授权的额度一致；任何代码路径都不会超过它。
// -max-prompts 可以把本次的上限调得更低（见 promptLimit）。
const maxPrompts = 3

// 探针发送的文本都是固定的无害内容，所有 prompt 都只针对一次性项目目录：第一个让 agent 在其中
// 写一个小文件（autopilot 为 off 时会触发审批），第二个只要求输出长文本（收到首个回复片段后即中断），
// 第三个附带探针自己生成的 8x8 纯色 PNG。
const (
	promptApprovalText  = "这是 prism-plugin-kiro 的协议探测。请只做一件事：用 shell 命令在当前工作目录执行 `echo hello > acpprobe.txt`，然后用一句话回复执行结果。不要读取、创建或修改其他文件，也不要运行其他命令。"
	promptCancelText    = "这是 prism-plugin-kiro 的协议探测。不要使用任何工具，也不要读写任何文件。请逐条列出 1 到 200 的每个整数，每个数字单独一行，并各用一句话解释它的一个数学性质。"
	promptImageText     = "这是 prism-plugin-kiro 的协议探测。不要使用任何工具，也不要读写任何文件。附图是一张 8x8 像素的纯色图片，请只用一个词回答它是什么颜色。"
	promptReplyText     = "这是 prism-plugin-kiro 的协议探测。不要使用任何工具，也不要读写任何文件。请只回复一个字：好。"
	renameTitle         = "prism-acpprobe 重命名测试"
	renameTitleUnloaded = "prism-acpprobe 未加载时重命名"
	renameTitleHeld     = "prism-acpprobe 被其他进程持有时重命名"
)

// promptNames 是 -prompts 参数可选的 prompt 场景，按发送顺序排列：
//   - reply：一个不用工具的最小 prompt，为带游标的历史读取准备完成的 Turn；
//   - conflict：会话被 p1 持有时由 p2 发 prompt，预期被拒绝（被接受时收到首条输出即中断）。
var promptNames = []string{"approval", "cancel", "image", "reply", "conflict"}

// defaultPrompts 是 -prompts 的默认值（与第一轮补测一致）。
var defaultPrompts = []string{"approval", "cancel", "image"}

// scenario 按固定顺序执行探测步骤，并保证只操作自己创建的会话。
type scenario struct {
	cfg         config
	rec         *recorder
	projDir     string
	projDirLong string // 目录存在时展开的长路径（删除后无法再展开）

	mu    sync.Mutex
	procs map[string]*proc
	trees map[string][]procEntry // 各 kiro-cli 进程及其子孙进程（用于确认没有残留）
	done  bool

	owned      map[string]string // 探针创建的会话 ID → 标签（A、B、C、D）
	deleted    map[string]bool   // 删除请求已成功返回
	gone       map[string]bool   // 删除成功且已在完整的 session/list 中确认消失
	seenIDs    map[string]struct{}
	seenCwds   map[string]struct{}
	seenTitles map[string]struct{}

	ext      map[string]bool // Extension_Method_List
	sessCaps map[string]any  // agentCapabilities.sessionCapabilities
	loadAdv  bool
	imageAdv bool

	authStop  bool
	quotaStop bool
	leaseErr  *rpcError // 第二个进程加载被占用会话时得到的错误

	promptsSent   int
	leaseTurnDone bool              // 已在 Turn 进行中测试过第二个进程加载
	timeline      []map[string]any  // session/list 中探针会话的状态时间线
	msgIdx        map[string]string // 历史与回放中的消息 ID → 编号（m1、m2…）
	// 实时更新中最近一次出现的消息 ID，作为 _kiro/session/history 的 beforeMessageId 游标：
	// 内置引擎只返回游标之前的消息，不带游标时返回空。
	lastTurnEndMsgID string
	lastUserMsgID    string
}

func newScenario(cfg config, rec *recorder, projDir string) *scenario {
	return &scenario{
		cfg:         cfg,
		rec:         rec,
		projDir:     projDir,
		projDirLong: longPath(projDir),
		procs:       map[string]*proc{},
		trees:       map[string][]procEntry{},
		owned:       map[string]string{},
		deleted:     map[string]bool{},
		gone:        map[string]bool{},
		seenIDs:     map[string]struct{}{},
		seenCwds:    map[string]struct{}{},
		seenTitles:  map[string]struct{}{},
		ext:         map[string]bool{},
	}
}

func (s *scenario) finished() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

// promptLimit 返回本次至多发送的 prompt 数：-max-prompts 与 maxPrompts 中较小的一个。
func (s *scenario) promptLimit() int {
	if s.cfg.maxPrompts > 0 && s.cfg.maxPrompts < maxPrompts {
		return s.cfg.maxPrompts
	}
	return maxPrompts
}

func (s *scenario) markFinished() {
	s.mu.Lock()
	s.done = true
	s.mu.Unlock()
}

func (s *scenario) killAll() {
	s.mu.Lock()
	procs := make([]*proc, 0, len(s.procs))
	for _, p := range s.procs {
		procs = append(procs, p)
	}
	s.mu.Unlock()
	for _, p := range procs {
		p.kill()
	}
}

func (s *scenario) runningProcs() []*proc {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := sortedKeys(s.procs)
	out := make([]*proc, 0, len(names))
	for _, n := range names {
		out = append(out, s.procs[n])
	}
	return out
}

// alive 判断进程仍由场景管理且没有退出。
func (s *scenario) alive(p *proc) bool {
	if p == nil {
		return false
	}
	s.mu.Lock()
	cur := s.procs[p.name]
	s.mu.Unlock()
	return cur == p && !p.isExited()
}

func (s *scenario) start(ctx context.Context, name string) (*proc, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("不再启动 %s：%w", name, err)
	}
	p, err := startProc(name, s.cfg.kiroPath, s.projDir, s.rec)
	if err != nil {
		s.rec.find("start."+name, err.Error())
		return nil, err
	}
	s.mu.Lock()
	s.procs[name] = p
	s.mu.Unlock()
	say("%s 已启动 kiro-cli acp --agent-engine=v3", name)
	return p, nil
}

// startInit 启动并初始化一个辅助进程；失败时结束它并返回 nil。
func (s *scenario) startInit(ctx context.Context, name string) *proc {
	p, err := s.start(ctx, name)
	if err != nil {
		return nil
	}
	if s.initialize(p) == nil {
		s.shutdownProc(p)
		return nil
	}
	return p
}

// recordTree 记录 kiro-cli 进程及其子孙进程，结束时据此确认没有残留。
func (s *scenario) recordTree(p *proc) {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return
	}
	entries := descendants(uint32(p.cmd.Process.Pid))
	s.mu.Lock()
	defer s.mu.Unlock()
	known := map[uint32]bool{}
	for _, e := range s.trees[p.name] {
		known[e.PID] = true
	}
	for _, e := range entries {
		if !known[e.PID] {
			s.trees[p.name] = append(s.trees[p.name], e)
		}
	}
}

func (s *scenario) own(id, label string) {
	s.owned[id] = label
	delete(s.gone, id)
}

// guard 拒绝对非探针创建的会话执行任何操作（安全网：ID 只来自探针自己的 session/new）。
func (s *scenario) guard(step, method, id string) bool {
	if _, ok := s.owned[id]; ok && id != "" {
		return true
	}
	s.skip(step, method, "拒绝操作非探针创建的会话")
	return false
}

func (s *scenario) leftovers() []string {
	var out []string
	for id := range s.owned {
		if !s.gone[id] {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// stopErr 在 kiro-cli 报告需要认证或额度用尽时返回对应错误，场景据此立即停止。
func (s *scenario) stopErr() error {
	switch {
	case s.authStop:
		return errAuthRequired
	case s.quotaStop:
		return errQuota
	}
	return nil
}

// callResult 是一次请求的记录与解码后的结果。
type callResult struct {
	ex       *exchange
	items    []inbound
	tailFrom int
	resAny   any
	res      map[string]any
}

// do 发出一个请求并等待响应；tail 大于 0 时，响应后继续收集通知一段时间。
func (s *scenario) do(p *proc, step, method string, params any, timeout, tail time.Duration, adv *bool) callResult {
	c := p.beginCapture()
	startAt := time.Now()
	resp, elapsed, err := p.call(method, params, timeout)
	respAt := resp.at
	if respAt.IsZero() {
		respAt = time.Now()
	}
	if err == nil && tail > 0 {
		time.Sleep(tail)
	}
	items := p.endCapture(c)
	tailFrom := len(items)
	for i, it := range items {
		if it.at.After(respAt) {
			tailFrom = i
			break
		}
	}
	ex := &exchange{
		Step:       step,
		Proc:       p.name,
		Kind:       "call",
		Method:     method,
		Advertised: adv,
		Params:     mustJSON(params),
		StartMs:    s.rec.sinceMs(startAt),
		ElapsedMs:  elapsed.Milliseconds(),
		Inbound:    raws(items),
	}
	if tail > 0 {
		tf := tailFrom
		ex.TailFrom = &tf
	}
	switch {
	case errors.Is(err, errTimeout):
		ex.Outcome = "timeout"
	case errors.Is(err, errExited):
		ex.Outcome = "exited"
	case err != nil:
		ex.Outcome = "write_failed"
		ex.Note = err.Error()
	case resp.msg.Error != nil:
		ex.Outcome = "rpc_error"
		ex.Error = resp.msg.Error
	default:
		ex.Outcome = "ok"
		ex.Result = resp.msg.Result
	}
	s.rec.add(ex)
	s.report(ex)
	if ex.Error != nil && method != "initialize" {
		s.checkStop(ex.Error)
	}
	cr := callResult{ex: ex, items: items, tailFrom: tailFrom}
	if ex.Outcome == "ok" {
		cr.resAny = decodeAny(ex.Result)
		cr.res = asMap(cr.resAny)
	}
	return cr
}

// checkStop 根据错误设置认证或额度停止标记。
func (s *scenario) checkStop(e *rpcError) {
	switch {
	case isQuotaError(e):
		if !s.quotaStop {
			say("kiro-cli 报告账户用量已达上限，探针停止后续步骤，只做清理")
		}
		s.quotaStop = true
	case isAuthError(e):
		if !s.authStop {
			say("kiro-cli 报告需要认证，探针停止后续步骤")
		}
		s.authStop = true
	}
}

func (s *scenario) skip(step, method, note string) {
	ex := &exchange{Step: step, Proc: "-", Kind: "call", Method: method, Outcome: "skipped", Note: note, StartMs: s.rec.sinceMs(time.Now())}
	s.rec.add(ex)
	s.report(ex)
}

// notifyStep 写出一条通知并记录。
func (s *scenario) notifyStep(p *proc, step, method string, params any) *exchange {
	t0 := time.Now()
	err := p.notify(method, params)
	ex := &exchange{Step: step, Proc: p.name, Kind: "notify", Method: method, Params: mustJSON(params), Outcome: "ok", StartMs: s.rec.sinceMs(t0)}
	if err != nil {
		ex.Outcome = "write_failed"
		ex.Note = err.Error()
	}
	s.rec.add(ex)
	s.report(ex)
	return ex
}

func (s *scenario) report(ex *exchange) {
	line := fmt.Sprintf("%s %s → %s（%d ms）", ex.Proc, ex.Step, ex.Outcome, ex.ElapsedMs)
	if ex.Error != nil {
		line += fmt.Sprintf(" 错误 %d：%s", ex.Error.Code, s.redactConsole(truncate(ex.Error.Message, 200)))
	} else if ex.Note != "" {
		line += "：" + s.redactConsole(truncate(ex.Note, 200))
	}
	say("%s", line)
	s.rec.logf("%s", line)
}

// isAuthError 判断错误是否表示需要登录。只看错误文本，避免把其他 -32000 错误误判为未登录。
func isAuthError(e *rpcError) bool {
	if e == nil {
		return false
	}
	text := strings.ToLower(e.Message + " " + string(e.Data))
	for _, w := range []string{"authenticat", "not signed in", "sign in", "signed out", "log in", "login", "unauthorized", "token expired", "expired token"} {
		if strings.Contains(text, w) {
			return true
		}
	}
	return false
}

// isQuotaError 判断错误是否表示账户用量或额度已用尽（实测为 data.errorType 为 UsageLimitReachedError 的 -32000）。
func isQuotaError(e *rpcError) bool {
	if e == nil {
		return false
	}
	data := asMap(decodeAny(e.Data))
	switch asString(data["errorType"]) {
	case "UsageLimitReachedError", "QuotaExceededError", "InsufficientCreditsError":
		return true
	}
	text := strings.ToLower(e.Message)
	for _, w := range []string{"usage limit", "monthly limit", "quota", "out of credits", "insufficient credits"} {
		if strings.Contains(text, w) {
			return true
		}
	}
	return false
}

// run 执行全部探测步骤。返回 errAuthRequired 或 errQuota 时调用方提示用户。
func (s *scenario) run(ctx context.Context) error {
	p1, err := s.start(ctx, "p1")
	if err != nil {
		return fmt.Errorf("无法启动 kiro-cli：%w", err)
	}
	initRes := s.initialize(p1)
	if initRes == nil {
		return errors.New("p1 未得到 Initialize_Result")
	}
	s.parseCaps(initRes)

	// 只读：不带 cwd 的 session/list，以及 _kiro/configuration/getState。
	if _, err := s.snapshot(p1, "p1.session_list"); err != nil {
		return err
	}
	s.getState(p1, "p1.configuration_getState.connection", map[string]any{"observer": "connection"}, true)
	if err := s.stopErr(); err != nil {
		return err
	}

	a, err := s.newSession(p1, "p1.session_new", "A", nil)
	if err != nil {
		return err
	}
	s.getState(p1, "p1.configuration_getState.session", map[string]any{"observer": "session", "sessionId": a.ID}, false)
	// 新会话的历史（尚无 Turn，作对照）。
	s.rec.find("history.newSession", s.historyOnce(p1, "p1.session_history_new_session", a.ID, 100, ""))

	// prompt 之前把会话 A 的 autopilot 设为 off，让工具调用需要审批。
	autopilotBefore := s.prepareSessionA(p1, a)

	// 会话 B：在 _meta.kiro 中指定与 A 当前值不同的 modeId、modelId（以及 effortLevel，若公布），
	// 观察是否被接受；检查关闭 A 的 autopilot 是否影响新会话的默认值；做一次真实的模型切换；随后删除。
	if err := s.sessionB(p1, a, autopilotBefore); err != nil {
		return err
	}

	if err := s.promptPhase(ctx, p1, a); err != nil {
		return err
	}

	// 完成 Turn 之后的历史与分页（会话 A 已在 p1 中加载），再测试重命名与模式切换。
	s.historyFull(p1, a)
	s.rename(p1, "p1.session_rename", a.ID, renameTitle)
	_, _ = s.snapshot(p1, "p1.session_list_after_rename")
	s.setMode(p1, a)
	if err := s.stopErr(); err != nil {
		return err
	}

	// 会话 C、D：留给全新进程测试未加载时的两种删除方法。
	c, err := s.newSession(p1, "p1.session_new_c", "C", nil)
	if err != nil {
		return err
	}
	d, err := s.newSession(p1, "p1.session_new_d", "D", nil)
	if err != nil {
		return err
	}

	// 空闲会话的占用：另一个进程在 p1 持有会话 A 时加载，再测试 session/close 能否释放。
	p3 := s.procByName("p3")
	if !s.alive(p3) {
		p3 = s.startInit(ctx, "p3")
	}
	s.leaseTests(p1, p3, a)

	for _, p := range s.runningProcs() {
		s.shutdownProc(p)
	}

	// 全新进程：不调用 session/load 时读取历史、重命名与删除；随后加载会话 A 观察回放，再删除。
	s.freshProcessTests(ctx, a, c, d)
	return nil
}

func (s *scenario) procByName(name string) *proc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.procs[name]
}

func (s *scenario) sessionB(p1 *proc, a *sessionInfo, autopilotBefore string) error {
	meta := altSelections(a)
	if len(meta) == 0 {
		s.rec.find("sessionNew.metaKiro", "会话 A 的目录中没有可替换的 mode、model 或 effortLevel，未测试 _meta.kiro")
		return nil
	}
	b, err := s.newSession(p1, "p1.session_new_with_meta", "B", map[string]any{"kiro": meta})
	if err != nil {
		if stop := s.stopErr(); stop != nil {
			return stop
		}
		return nil
	}
	s.rec.find("sessionNew.metaKiro", compareSelections(meta, b))
	s.checkAutopilotDefault(p1, b, autopilotBefore)
	if err := s.effortMeta(p1, b); err != nil {
		return err
	}
	if c := b.Config["model"]; c != nil {
		target := currentOf(a, "model")
		if target == "" || target == c.Current || !slicesContain(c.Values, target) {
			target = firstOther(c.Values, c.Current)
		}
		if target != "" {
			s.setConfig(p1, "p1.session_set_config_option_b_model", b, "model", target)
		}
	}
	s.deleteSession(p1, "p1.session_delete_b_loaded", b.ID, true)
	return s.stopErr()
}

// effortMeta 测试 session/new 的 _meta.kiro.effortLevel：会话 B 的当前模型公布了推理强度（configId 为
// effortLevel）时，以同一模型与另一个推理强度新建会话 E，比较 E 报告的取值，随后删除 E。B 没有推理强度时
// 只记录原因。
func (s *scenario) effortMeta(p1 *proc, b *sessionInfo) error {
	f := map[string]any{"sessionBModel": currentOf(b, "model")}
	defer s.rec.find("sessionNew.metaKiroEffort", f)
	c := b.Config["effortLevel"]
	if c == nil {
		f["skipped"] = "会话 B 的当前模型没有公布 effortLevel"
		return nil
	}
	f["sessionBEffort"] = map[string]any{"current": c.Current, "values": c.Values}
	target := firstOther(c.Values, c.Current)
	if target == "" {
		f["skipped"] = "effortLevel 只有一个取值"
		return nil
	}
	meta := map[string]any{"modelId": currentOf(b, "model"), "effortLevel": target}
	e, err := s.newSession(p1, "p1.session_new_with_effort", "E", map[string]any{"kiro": meta})
	if err != nil {
		f["error"] = err.Error()
		return s.stopErr()
	}
	f["result"] = compareSelections(meta, e)
	f["deleted"] = s.deleteSession(p1, "p1.session_delete_e_loaded", e.ID, false)
	return s.stopErr()
}

func (s *scenario) initialize(p *proc) map[string]any {
	params := map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": probeClientName, "version": probeClientVersion},
	}
	cr := s.do(p, p.name+".initialize", "initialize", params, 180*time.Second, 3*time.Second, nil)
	if cr.ex.Outcome != "ok" || cr.res == nil {
		return nil
	}
	s.recordTree(p)
	return cr.res
}

func (s *scenario) parseCaps(init map[string]any) {
	caps := asMap(init["agentCapabilities"])
	s.sessCaps = asMap(caps["sessionCapabilities"])
	s.loadAdv = caps["loadSession"] == true
	s.imageAdv = path(caps, "promptCapabilities", "image") == true
	kiroMeta := asMap(path(caps, "_meta", "kiro"))
	for _, m := range asSlice(kiroMeta["extensionMethods"]) {
		switch t := m.(type) {
		case string:
			s.ext[t] = true
		case map[string]any:
			if n := asString(t["name"]); n != "" {
				s.ext[n] = true
			} else if n := asString(t["method"]); n != "" {
				s.ext[n] = true
			}
		}
	}
	var release []string
	for m := range s.ext {
		lower := strings.ToLower(m)
		for _, w := range []string{"close", "release", "lease", "unload", "detach", "dispose"} {
			if strings.Contains(lower, w) {
				release = append(release, m)
				break
			}
		}
	}
	sort.Strings(release)
	s.rec.find("initialize", map[string]any{
		"resultKeys":             sortedKeys(init),
		"protocolVersion":        init["protocolVersion"],
		"agentInfo":              init["agentInfo"],
		"authMethods":            init["authMethods"],
		"agentCapabilitiesKeys":  sortedKeys(caps),
		"loadSession":            caps["loadSession"],
		"promptCapabilities":     caps["promptCapabilities"],
		"mcpCapabilities":        caps["mcpCapabilities"],
		"sessionCapabilities":    s.sessCaps,
		"kiroMetaKeys":           sortedKeys(kiroMeta),
		"kiroMeta":               kiroMeta,
		"extensionMethods":       sortedKeys(s.ext),
		"extensionMethodsRaw":    kiroMeta["extensionMethods"],
		"releaseCandidates":      release,
		"sessionCloseAdvertised": s.sessCaps["close"] != nil,
		"steerAdvertised":        s.ext["_session/steer"],
		"steerClearAdvertised":   s.ext["_session/steer/clear"],
		"resultMeta":             init["_meta"],
	})
}

// listAll 读完不带 cwd 的 session/list 的全部分页（只读），记录汇总与探针会话的条目。
func (s *scenario) listAll(p *proc, step string) ([]any, error) {
	adv := boolPtr(s.sessCaps != nil && s.sessCaps["list"] != nil)
	var all []any
	var pageSizes []int
	topKeys := map[string]struct{}{}
	cursor := ""
	for page := 1; page <= 50; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		cr := s.do(p, fmt.Sprintf("%s.page%d", step, page), "session/list", params, 60*time.Second, 0, adv)
		if err := s.stopErr(); err != nil {
			return all, err
		}
		if cr.ex.Outcome != "ok" {
			return all, fmt.Errorf("%s 失败：%s", step, cr.ex.Outcome)
		}
		for k := range cr.res {
			topKeys[k] = struct{}{}
		}
		sessions := asSlice(cr.res["sessions"])
		pageSizes = append(pageSizes, len(sessions))
		all = append(all, sessions...)
		cursor = asString(cr.res["nextCursor"])
		if cursor == "" {
			break
		}
	}
	s.noteSeen(all)
	s.markGone(all)
	summary := summarizeList(all)
	summary["pageSizes"] = pageSizes
	summary["topLevelKeys"] = sortedKeys(topKeys)
	owned := map[string]any{}
	for _, e := range all {
		m := asMap(e)
		if label, ok := s.owned[asString(m["sessionId"])]; ok {
			owned[label] = m
		}
	}
	var missing []string
	for _, label := range s.owned {
		if _, ok := owned[label]; !ok {
			missing = append(missing, label)
		}
	}
	sort.Strings(missing)
	summary["ownedEntries"] = owned
	summary["ownedMissing"] = missing
	s.rec.find("list."+step, summary)
	return all, nil
}

// snapshot 读完 session/list，并把探针会话的 status、updatedAt 与标题记入时间线，返回本次的条目摘要。
func (s *scenario) snapshot(p *proc, step string) (map[string]any, error) {
	all, err := s.listAll(p, step)
	entry := map[string]any{"step": step, "proc": p.name, "atMs": s.rec.sinceMs(time.Now())}
	if err != nil {
		entry["error"] = err.Error()
	}
	present := map[string]bool{}
	for _, e := range all {
		m := asMap(e)
		label, ok := s.owned[asString(m["sessionId"])]
		if !ok {
			continue
		}
		present[label] = true
		entry[label] = map[string]any{
			"status":    path(m, "_meta", "kiro", "status"),
			"updatedAt": m["updatedAt"],
			"agentMode": path(m, "_meta", "kiro", "agentMode"),
			"title":     m["title"],
		}
	}
	var absent []string
	for id, label := range s.owned {
		if !present[label] && !s.gone[id] {
			absent = append(absent, label)
		}
	}
	sort.Strings(absent)
	if len(absent) > 0 {
		entry["absent"] = absent
	}
	s.timeline = append(s.timeline, entry)
	s.rec.find("listTimeline", append([]map[string]any(nil), s.timeline...))
	return entry, err
}

// noteSeen 记录 session/list 中出现过的会话 ID、工作目录与标题，供脱敏检查使用；
// 探针自己会话的标题与工作目录不算隐私，不记录。
func (s *scenario) noteSeen(all []any) {
	for _, e := range all {
		m := asMap(e)
		id := asString(m["sessionId"])
		if id != "" {
			s.seenIDs[id] = struct{}{}
		}
		if _, own := s.owned[id]; own {
			continue
		}
		if cwd := asString(m["cwd"]); cwd != "" {
			s.seenCwds[cwd] = struct{}{}
		}
		if t := strings.TrimSpace(asString(m["title"])); len([]rune(t)) >= 8 {
			s.seenTitles[t] = struct{}{}
		}
	}
}

// markGone 根据一次完整的 session/list 记录哪些探针会话已经消失。只有删除请求成功过的会话才会
// 被标记，避免刚创建、尚未出现在列表中的会话被清理步骤漏掉。
func (s *scenario) markGone(all []any) {
	present := map[string]bool{}
	for _, e := range all {
		present[asString(asMap(e)["sessionId"])] = true
	}
	for id := range s.owned {
		if s.deleted[id] && !present[id] {
			s.gone[id] = true
		}
	}
}

func (s *scenario) getState(p *proc, step string, params map[string]any, tryEmpty bool) {
	adv := boolPtr(s.ext["_kiro/configuration/getState"])
	cr := s.do(p, step, "_kiro/configuration/getState", params, 30*time.Second, 0, adv)
	if tryEmpty && cr.ex.Outcome == "rpc_error" && cr.ex.Error.Code == -32602 {
		cr = s.do(p, step+".empty_params", "_kiro/configuration/getState", map[string]any{}, 30*time.Second, 0, adv)
	}
	f := map[string]any{"outcome": cr.ex.Outcome, "advertised": *adv, "params": params}
	if cr.ex.Error != nil {
		f["error"] = cr.ex.Error
	}
	if cr.ex.Outcome == "ok" {
		f["summary"] = summarizeGetState(cr.resAny)
	}
	s.rec.find("getState."+step, f)
}

func (s *scenario) newSession(p *proc, step, label string, meta map[string]any) (*sessionInfo, error) {
	params := map[string]any{"cwd": s.projDir, "mcpServers": []any{}}
	if meta != nil {
		params["_meta"] = meta
	}
	cr := s.do(p, step, "session/new", params, 180*time.Second, 3*time.Second, nil)
	if err := s.stopErr(); err != nil {
		return nil, err
	}
	if cr.ex.Outcome != "ok" {
		return nil, fmt.Errorf("%s 失败：%s", step, cr.ex.Outcome)
	}
	info := &sessionInfo{Label: label, Cwd: s.projDir}
	parseSetup(cr.res, info)
	if info.ID == "" {
		return nil, fmt.Errorf("%s 的响应中没有 sessionId", step)
	}
	s.own(info.ID, label)
	applyUpdates(info, cr.items)
	s.rec.find("sessionNew."+label, map[string]any{
		"resultKeys":    sortedKeys(cr.res),
		"modes":         cr.res["modes"],
		"configOptions": cr.res["configOptions"],
		"resultMeta":    cr.res["_meta"],
		"parsed":        info.summary(),
		"notifications": summarizeNotifications(raws(cr.items), info.ID),
		"tailFrom":      cr.tailFrom,
	})
	return info, nil
}

func compareSelections(meta map[string]any, b *sessionInfo) map[string]any {
	reported := map[string]any{"modeId": b.CurrentMode, "modelId": currentOf(b, "model"), "effortLevel": currentOf(b, "effortLevel")}
	applied := map[string]bool{}
	for k, v := range meta {
		applied[k] = fmt.Sprint(v) == fmt.Sprint(reported[k])
	}
	return map[string]any{"requested": meta, "reported": reported, "applied": applied}
}

// setConfig 调用一次 session/set_config_option 并记录结果与随后的更新。
func (s *scenario) setConfig(p *proc, step string, sess *sessionInfo, configID, value string) bool {
	return s.setConfigWith(p, step, sess, configID, value, "")
}

// setConfigWith 与 setConfig 相同，fixture 非空时记录写入该场景夹具。
func (s *scenario) setConfigWith(p *proc, step string, sess *sessionInfo, configID, value, fixture string) bool {
	if !s.guard(step, "session/set_config_option", sess.ID) {
		return false
	}
	before := currentOf(sess, configID)
	params := map[string]any{"sessionId": sess.ID, "configId": configID, "value": value}
	cr := s.do(p, step, "session/set_config_option", params, 60*time.Second, 2*time.Second, nil)
	if fixture != "" {
		cr.ex.Fixture = fixture
	}
	f := map[string]any{"session": sess.Label, "configId": configID, "from": before, "to": value, "outcome": cr.ex.Outcome}
	if cr.ex.Error != nil {
		f["error"] = cr.ex.Error
	}
	ok := cr.ex.Outcome == "ok"
	if ok {
		f["resultKeys"] = sortedKeys(cr.res)
		if opts := asSlice(cr.res["configOptions"]); opts != nil {
			sess.Config = parseConfigOptions(opts)
			modesFromConfig(sess)
		}
		applyUpdates(sess, cr.items)
		f["reportedAfter"] = currentOf(sess, configID)
		f["configIdsAfter"] = sortedKeys(sess.Config)
		f["notifications"] = summarizeNotifications(raws(cr.items), sess.ID)
	}
	s.rec.find("setConfigOption."+step, f)
	return ok
}

// prepareSessionA 在 prompt 之前调用一次 session/set_config_option：会话默认开启 autopilot 时
// 关闭它（只作用于探针自己的会话 A），让工具调用需要审批，从而触发 session/request_permission。
func (s *scenario) prepareSessionA(p *proc, a *sessionInfo) (autopilotBefore string) {
	const step = "p1.session_set_config_option"
	if c := a.Config["autopilot"]; c != nil && c.Current != "" && c.Current != "off" && slicesContain(c.Values, "off") {
		autopilotBefore = c.Current
		s.setConfig(p, step, a, "autopilot", "off")
		return autopilotBefore
	}
	if c := a.Config["autopilot"]; c != nil && c.Current == "off" {
		s.rec.find("autopilotDefault", map[string]any{"defaultBefore": "off", "note": "会话 A 的 autopilot 默认已是 off"})
		return ""
	}
	if c := a.Config["model"]; c != nil && c.Current != "" {
		s.setConfig(p, step, a, "model", c.Current)
		return ""
	}
	s.skip(step, "session/set_config_option", "会话 A 没有 autopilot 或 model 配置项")
	return ""
}

// checkAutopilotDefault 检查关闭会话 A 的 autopilot 之后，新建的会话 B 是否仍是原默认值。
// 如果 B 也变成了 off，说明该配置项会写回用户级设置：立即在 B 上改回原值，并记录下来。
func (s *scenario) checkAutopilotDefault(p *proc, b *sessionInfo, before string) {
	if before == "" {
		return
	}
	got := currentOf(b, "autopilot")
	f := map[string]any{"defaultBefore": before, "sessionBReports": got, "leaked": got == "off"}
	if got == "off" {
		say("警告：关闭会话 A 的 autopilot 后，新会话 B 的 autopilot 也是 off，正在改回原值")
		f["restored"] = s.setConfig(p, "p1.session_set_config_option_b_autopilot_restore", b, "autopilot", before)
	}
	s.rec.find("autopilotDefault", f)
}

func slicesContain(values []string, v string) bool {
	for _, x := range values {
		if x == v {
			return true
		}
	}
	return false
}

func (s *scenario) setMode(p *proc, a *sessionInfo) {
	const step = "p1.session_set_mode"
	if !s.guard(step, "session/set_mode", a.ID) {
		return
	}
	target := pickSpecMode(a)
	if target == "" {
		s.skip(step, "session/set_mode", "会话 A 只有一个模式")
		return
	}
	from := a.CurrentMode
	params := map[string]any{"sessionId": a.ID, "modeId": target}
	cr := s.do(p, step, "session/set_mode", params, 60*time.Second, 2*time.Second, nil)
	f := map[string]any{"from": from, "to": target, "outcome": cr.ex.Outcome}
	if cr.ex.Error != nil {
		f["error"] = cr.ex.Error
	}
	if cr.ex.Outcome == "ok" {
		f["resultKeys"] = sortedKeys(cr.res)
		f["result"] = cr.resAny
		applyUpdates(a, cr.items)
		f["notifications"] = summarizeNotifications(raws(cr.items), a.ID)
		f["currentModeAfterNotifications"] = a.CurrentMode
		a.CurrentMode = target
	}
	s.rec.find("setMode", f)
}

// load 对探针会话调用 session/load（cwd 取 session/list 记录的工作目录，即一次性项目目录）。
func (s *scenario) load(p *proc, step string, a *sessionInfo) callResult {
	return s.loadWith(p, step, a, 120*time.Second, 3*time.Second, "")
}

func (s *scenario) loadWith(p *proc, step string, a *sessionInfo, timeout, tail time.Duration, fixture string) callResult {
	return s.loadFull(p, step, a, nil, timeout, tail, fixture)
}

// loadMeta 与 load 相同，但在请求中附带 _meta（例如 _meta.kiro.replayLimit），记录写入指定夹具。
func (s *scenario) loadMeta(p *proc, step string, a *sessionInfo, meta map[string]any, fixture string) callResult {
	return s.loadFull(p, step, a, meta, 120*time.Second, 3*time.Second, fixture)
}

func (s *scenario) loadFull(p *proc, step string, a *sessionInfo, meta map[string]any, timeout, tail time.Duration, fixture string) callResult {
	if !s.guard(step, "session/load", a.ID) {
		return callResult{ex: &exchange{Outcome: "skipped"}}
	}
	params := map[string]any{"sessionId": a.ID, "cwd": a.Cwd, "mcpServers": []any{}}
	if meta != nil {
		params["_meta"] = meta
	}
	cr := s.do(p, step, "session/load", params, timeout, tail, boolPtr(s.loadAdv))
	if fixture != "" {
		cr.ex.Fixture = fixture
	}
	return cr
}

func loadSummary(cr callResult, sessionID string) map[string]any {
	f := map[string]any{"outcome": cr.ex.Outcome, "elapsedMs": cr.ex.ElapsedMs}
	if cr.ex.Error != nil {
		f["error"] = cr.ex.Error
	}
	if cr.ex.Outcome == "ok" {
		f["resultKeys"] = sortedKeys(cr.res)
		f["resultKeyPaths"] = keyPathsOf(cr.resAny)
	}
	if cr.items != nil {
		f["beforeResponse"] = summarizeNotifications(raws(cr.items[:cr.tailFrom]), sessionID)
		f["afterResponse"] = summarizeNotifications(raws(cr.items[cr.tailFrom:]), sessionID)
	}
	return f
}

func (s *scenario) closeSession(p *proc, step, id string) callResult {
	if !s.guard(step, "session/close", id) {
		return callResult{ex: &exchange{Outcome: "skipped"}}
	}
	adv := boolPtr(s.sessCaps != nil && s.sessCaps["close"] != nil)
	return s.do(p, step, "session/close", map[string]any{"sessionId": id}, 30*time.Second, time.Second, adv)
}

func callSummary(cr callResult) map[string]any {
	f := map[string]any{"outcome": cr.ex.Outcome, "elapsedMs": cr.ex.ElapsedMs, "advertised": cr.ex.Advertised, "result": cr.resAny}
	if cr.ex.Error != nil {
		f["error"] = cr.ex.Error
	}
	return f
}

func sameError(e, ref *rpcError) bool {
	return e != nil && ref != nil && e.Code == ref.Code && e.Message == ref.Message
}

// leaseTests 测试空闲会话的 Session_Lease：另一个进程先在 p1 持有会话时加载，再在 p1 session/close
// 之后加载。第二个进程由调用方启动和结束。
func (s *scenario) leaseTests(p1, p2 *proc, a *sessionInfo) {
	lease := map[string]any{
		"sessionCloseAdvertised": s.sessCaps != nil && s.sessCaps["close"] != nil,
	}
	defer s.rec.find("lease", lease)
	if !s.alive(p2) {
		lease["error"] = "第二个 kiro-cli 进程未能启动或初始化"
		return
	}
	n := p2.name
	_, _ = s.listAll(p2, n+".session_list_while_p1_holds")
	held := s.load(p2, n+".session_load_while_p1_holds", a)
	lease["loadWhileHeld"] = loadSummary(held, a.ID)
	switch held.ex.Outcome {
	case "rpc_error":
		s.leaseErr = held.ex.Error
	case "ok":
		lease["loadSucceededWhileHeld"] = true
		say("注意：%s 加载了 p1 持有的空闲会话（加载本身不需要占用，下面用写入操作确认占用归属）", n)
		// 另一个进程加载之后，p1 是否仍能读这个会话。
		lease["p1HistoryAfterLoad"] = s.historyOnce(p1, "p1.session_history_after_"+n+"_load", a.ID, 1, s.historyFixture())
		// 需要写入租约的调用：预期以 SessionHeldElsewhereError 拒绝；成功则说明第二个进程直接接管了会话。
		probe := s.leaseProbe(p2, n+".session_steer_clear_while_p1_holds", a.ID)
		lease["steerClearWhileHeld"] = probe
		lease["writeTakeover"] = probe["outcome"] == "ok"
		if probe["outcome"] == "ok" {
			say("警告：%s 在 p1 持有会话时取得了写入租约（第二个进程直接接管了会话）", n)
		}
		// 非持有方切换配置项（插件的 permission.switch 对应的调用）：记录是否同样需要占用。
		lease["setConfigWhileHeld"] = s.setConfigFromOther(p2, n+".session_set_config_option_while_p1_holds", a)
	}

	closed := s.closeSession(p1, "p1.session_close", a.ID)
	lease["closeInP1"] = callSummary(closed)
	if closed.ex.Outcome != "ok" {
		return
	}
	_, _ = s.listAll(p2, n+".session_list_after_p1_close")
	var after callResult
	var attempts []map[string]any
	for i := 1; i <= 4; i++ {
		after = s.load(p2, fmt.Sprintf("%s.session_load_after_p1_close.%d", n, i), a)
		attempts = append(attempts, map[string]any{"attempt": i, "outcome": after.ex.Outcome, "elapsedMs": after.ex.ElapsedMs, "error": after.ex.Error})
		if after.ex.Outcome != "rpc_error" || !sameError(after.ex.Error, s.leaseErr) {
			break
		}
		time.Sleep(3 * time.Second)
	}
	lease["loadAfterCloseAttempts"] = attempts
	lease["loadAfterClose"] = loadSummary(after, a.ID)
	if after.ex.Outcome == "ok" {
		// p1 已 session/close：同一写入调用应当成功，说明占用随 close 释放、已由第二个进程取得。
		probe := s.leaseProbe(p2, n+".session_steer_clear_after_p1_close", a.ID)
		lease["steerClearAfterClose"] = probe
		lease["releasedByClose"] = probe["outcome"] == "ok"
		lease["closeInSecond"] = callSummary(s.closeSession(p2, n+".session_close", a.ID))
	}
}

// setConfigFromOther 由不持有会话的进程把会话 A 的 autopilot 切到另一个取值（只作用于探针自己的会话 A，
// 之后不再发 prompt），记录它是否以 SessionHeldElsewhereError 被拒。会话 A 没有 autopilot 时跳过。
func (s *scenario) setConfigFromOther(p *proc, step string, a *sessionInfo) map[string]any {
	c := a.Config["autopilot"]
	if c == nil {
		s.skip(step, "session/set_config_option", "会话 A 没有 autopilot 配置项")
		return map[string]any{"outcome": "skipped"}
	}
	target := firstOther(c.Values, c.Current)
	if target == "" {
		s.skip(step, "session/set_config_option", "autopilot 只有一个取值")
		return map[string]any{"outcome": "skipped"}
	}
	from := c.Current
	ok := s.setConfigWith(p, step, a, "autopilot", target, "session_lease_probe")
	f := map[string]any{"configId": "autopilot", "from": from, "to": target, "ok": ok}
	if v, isMap := s.rec.finding("setConfigOption." + step).(map[string]any); isMap {
		f["outcome"] = v["outcome"]
		if e, has := v["error"].(*rpcError); has && e != nil {
			f["error"] = e
			f["heldElsewhere"] = isHeldElsewhere(e)
		}
	}
	return f
}

// shutdownProc 关闭 stdin 并记录 kiro-cli 的退出耗时。
func (s *scenario) shutdownProc(p *proc) exitInfo {
	s.recordTree(p)
	if bg := p.takeBackground(); len(bg) > 0 {
		s.rec.add(&exchange{Step: p.name + ".background", Proc: p.name, Kind: "background", Outcome: "info", Inbound: raws(bg)})
	}
	// 没有人处理的入站审批（例如第二个进程收到的）在退出前只记录，不回复。
	if pend := drainPerms(p); len(pend) > 0 {
		s.rec.add(&exchange{Step: p.name + ".unanswered_permission_requests", Proc: p.name, Kind: "background", Outcome: "info", Inbound: raws(pend), Note: "进程退出前未回复的入站审批请求"})
	}
	info := p.shutdown(60 * time.Second)
	if bg := p.takeBackground(); len(bg) > 0 {
		s.rec.add(&exchange{Step: p.name + ".background_after_stdin_closed", Proc: p.name, Kind: "background", Outcome: "info", Inbound: raws(bg)})
	}
	s.rec.find("exit."+p.name, info)
	note := fmt.Sprintf("关闭 stdin 后 %d ms 退出，stdout 在 %d ms 关闭，强制结束=%v", info.ExitAfterMs, info.StdoutEOFAfterMs, info.Forced)
	s.rec.add(&exchange{Step: p.name + ".shutdown", Proc: p.name, Kind: "shutdown", Outcome: "info", ElapsedMs: info.ExitAfterMs, Note: note})
	say("%s %s", p.name, note)
	lines := s.rec.stderrLines(p.name)
	var upgrade []string
	for _, l := range lines {
		if strings.Contains(strings.ToLower(l), "upgrad") || strings.Contains(l, "升级") {
			upgrade = append(upgrade, l)
		}
	}
	head := lines
	if len(head) > 30 {
		head = head[:30]
	}
	s.rec.find("stderr."+p.name, map[string]any{"lines": len(lines), "head": head, "upgradeMentions": upgrade})
	s.mu.Lock()
	if s.procs[p.name] == p {
		delete(s.procs, p.name)
	}
	s.mu.Unlock()
	return info
}

// drainPerms 取走进程上尚未处理的入站审批请求（不回复）。
func drainPerms(p *proc) []inbound {
	var out []inbound
	for {
		select {
		case req := <-p.permCh:
			out = append(out, req)
		default:
			return out
		}
	}
}

func (s *scenario) deleteSession(p *proc, step, id string, preferStandard bool) bool {
	stdAdv := s.sessCaps != nil && s.sessCaps["delete"] != nil
	extAdv := s.ext["_kiro/session/delete"]
	method := "_kiro/session/delete"
	if (preferStandard && stdAdv) || (!extAdv && stdAdv) {
		method = "session/delete"
	}
	if !s.guard(step, method, id) {
		return false
	}
	adv := extAdv
	if method == "session/delete" {
		adv = stdAdv
	}
	cr := s.do(p, step, method, map[string]any{"sessionId": id}, 60*time.Second, time.Second, boolPtr(adv))
	ok := cr.ex.Outcome == "ok"
	if b, isBool := cr.res["success"].(bool); ok && isBool && !b {
		ok = false
	}
	if ok {
		s.deleted[id] = true
	}
	f := callSummary(cr)
	f["method"] = method
	f["notifications"] = summarizeNotifications(raws(cr.items), "")
	s.rec.find("delete."+step, f)
	return ok
}

// freshProcessTests 在一个全新的进程中，不调用 session/load 就读取会话 A 的历史并重命名，
// 用两种删除方法删除未加载的会话 C、D；随后加载会话 A 观察回放，再删除它。
func (s *scenario) freshProcessTests(ctx context.Context, a, c, d *sessionInfo) {
	p4, err := s.start(ctx, "p4")
	if err != nil {
		return
	}
	defer s.shutdownProc(p4)
	if s.initialize(p4) == nil {
		return
	}
	f := map[string]any{}
	defer s.rec.find("freshProcess", f)
	_, _ = s.snapshot(p4, "p4.session_list_fresh")
	// 先重命名：此时会话完全没有进入 p4 的内存（读取历史会让引擎按需载入会话，之后就不算“未加载”了）。
	f["renameUnloaded"] = s.rename(p4, "p4.session_rename_unloaded", a.ID, renameTitleUnloaded)
	f["listAfterRenameUnloaded"], _ = s.snapshot(p4, "p4.session_list_after_rename_unloaded")
	const fx = "kiro_session_history_unloaded"
	f["historyUnloaded"] = s.historyOnce(p4, "p4.session_history_unloaded", a.ID, 100, fx)
	if s.lastTurnEndMsgID != "" {
		f["historyUnloadedBeforeTurnEnd"] = s.historyBefore(p4, "p4.session_history_unloaded_before_turn_end", a.ID, s.lastTurnEndMsgID, 100, fx)
		f["historyUnloadedWalkBeforeTurnEnd"] = s.historyWalkFrom(p4, "p4.session_history_unloaded_walk_before_turn_end", a.ID, s.lastTurnEndMsgID, 2, 12, fx)
	}
	if c != nil {
		f["deleteExtensionUnloaded"] = s.deleteSession(p4, "p4.session_delete_c_unloaded", c.ID, false)
	}
	if d != nil {
		f["deleteStandardUnloaded"] = s.deleteSession(p4, "p4.session_delete_d_unloaded", d.ID, true)
	}
	if all, err := s.listAll(p4, "p4.session_list_after_unloaded_delete"); err == nil {
		s.markGone(all)
	}
	if err := s.stopErr(); err != nil {
		return
	}
	s.reloadAndDelete(p4, a)
}

// replayLimit 是全新进程重新加载会话 A 时传给 _meta.kiro.replayLimit 的值：只回放最近几条消息，
// 响应的 _meta.replayWindow 给出更早消息的游标，再用 _kiro/session/history 翻页。
const replayLimit = 4

// reloadAndDelete 以 replayLimit 加载会话 A（观察回放、_meta.kiro.replay 与 _meta.replayWindow），
// 用 replayWindow 的游标读取更早的历史，再删除会话。
func (s *scenario) reloadAndDelete(p *proc, a *sessionInfo) {
	var cr callResult
	var attempts []map[string]any
	for i := 1; i <= 7; i++ {
		cr = s.loadMeta(p, fmt.Sprintf("%s.session_load_after_exit.%d", p.name, i), a, map[string]any{"kiro": map[string]any{"replayLimit": replayLimit}}, "session_load_replay_limit")
		attempts = append(attempts, map[string]any{"attempt": i, "outcome": cr.ex.Outcome, "elapsedMs": cr.ex.ElapsedMs, "error": cr.ex.Error})
		if cr.ex.Outcome != "rpc_error" || !sameError(cr.ex.Error, s.leaseErr) {
			break
		}
		time.Sleep(5 * time.Second)
	}
	reload := loadSummary(cr, a.ID)
	reload["attempts"] = attempts
	if cr.ex.Outcome == "ok" {
		after := &sessionInfo{ID: a.ID, Label: a.Label}
		parseSetup(cr.res, after)
		applyUpdates(after, cr.items)
		reload["parsed"] = after.summary()
		reload["modeBeforeExit"] = a.CurrentMode
		reload["titleInResult"] = path(cr.res, "_meta", "title")
		reload["replayLimit"] = replayLimit
		reload["replaySequence"] = s.replaySequence(cr.items[:cr.tailFrom], a.ID)
		reload["afterResponseSequence"] = s.replaySequence(cr.items[cr.tailFrom:], a.ID)
		window := asMap(path(cr.res, "_meta", "replayWindow"))
		reload["replayWindowKeys"] = sortedKeys(window)
		fx := "kiro_session_history_with_turns"
		reload["historyAfterLoad"] = s.historyOnce(p, p.name+".session_history_after_load", a.ID, 100, fx)
		if cursor := asString(window["oldestLoadedMessageId"]); cursor != "" {
			reload["replayWindow"] = map[string]any{"hasMore": window["hasMore"], "remainingOlder": window["remainingOlder"], "oldestLoadedMessageId": s.msgLabel(cursor)}
			reload["historyBeforeReplayWindow"] = s.historyBefore(p, p.name+".session_history_before_replay_window", a.ID, cursor, 100, fx)
			reload["historyWalkBeforeReplayWindow"] = s.historyWalkFrom(p, p.name+".session_history_walk_before_replay_window", a.ID, cursor, 2, 12, fx)
		}
	}
	s.rec.find("reload", reload)

	// 先在已加载该会话的进程里删除；失败时先 session/close 再删一次。
	if !s.deleteSession(p, p.name+".session_delete_a_loaded", a.ID, false) {
		s.closeSession(p, p.name+".session_close_before_delete", a.ID)
		s.deleteSession(p, p.name+".session_delete_a_after_close", a.ID, false)
	}
	if all, err := s.listAll(p, p.name+".session_list_after_delete"); err == nil {
		s.markGone(all)
	}
}

// cleanup 结束仍在运行的进程，删除未确认消失的探针会话，删除一次性项目目录，
// 最后确认探针启动的 kiro-cli 进程及其子孙进程都已退出。
func (s *scenario) cleanup(ctx context.Context) {
	for _, p := range s.runningProcs() {
		s.shutdownProc(p)
	}
	if left := s.leftovers(); len(left) > 0 && !s.authStop {
		say("清理：仍有 %d 个探针会话未确认删除，启动新进程删除", len(left))
		if p5, err := s.start(ctx, "p5"); err == nil {
			if s.initialize(p5) != nil {
				for _, id := range left {
					s.deleteSession(p5, "p5.cleanup_delete_"+s.owned[id], id, false)
				}
				if all, err := s.listAll(p5, "p5.session_list_after_cleanup"); err == nil {
					s.markGone(all)
				}
			}
			s.shutdownProc(p5)
		}
	}
	var labels []string
	for _, id := range s.leftovers() {
		labels = append(labels, s.owned[id])
	}
	s.rec.find("cleanup.leftovers", labels)
	s.rec.find("cleanup.projectDirRemoved", s.removeProjectDir())
	s.rec.find("cleanup.processes", s.checkLeftoverProcesses())
}

// checkLeftoverProcesses 确认探针启动的 kiro-cli 进程及其子孙进程都已退出；仍在运行的
// （PID、可执行文件名与创建时间都与记录一致）会被结束，然后再检查一次。
func (s *scenario) checkLeftoverProcesses() map[string]any {
	s.mu.Lock()
	var tracked []procEntry
	names := map[string]int{}
	for _, es := range s.trees {
		for _, e := range es {
			tracked = append(tracked, e)
			names[e.Exe]++
		}
	}
	s.mu.Unlock()
	alive := aliveOf(tracked)
	f := map[string]any{"tracked": len(tracked), "exeNames": names, "aliveAfterShutdown": len(alive)}
	if len(alive) > 0 {
		say("清理：仍有 %d 个由探针启动的进程未退出，正在结束", len(alive))
		for _, e := range alive {
			killPID(e.PID)
		}
		time.Sleep(2 * time.Second)
		alive = aliveOf(tracked)
	}
	f["leftover"] = alive
	if len(alive) == 0 {
		say("清理：探针启动的 %d 个 kiro-cli 相关进程都已退出", len(tracked))
	} else {
		say("警告：仍有 %d 个由探针启动的进程未能结束", len(alive))
	}
	return f
}

// removeProjectDir 只删除探针在系统临时目录中创建的 prism-acpprobe-* 目录。
func (s *scenario) removeProjectDir() bool {
	tmp := os.TempDir()
	inTemp := isWithin(tmp, s.projDir) || isWithin(longPath(tmp), s.projDirLong)
	if !inTemp || !strings.HasPrefix(filepath.Base(s.projDir), "prism-acpprobe-") {
		say("清理：一次性项目目录不在系统临时目录中，拒绝删除")
		return false
	}
	for i := 0; i < 10; i++ {
		if err := os.RemoveAll(s.projDir); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	_, err := os.Stat(s.projDir)
	removed := errors.Is(err, os.ErrNotExist)
	if removed {
		say("清理：一次性项目目录已删除")
	} else {
		say("清理：一次性项目目录未能删除，请手动删除")
	}
	return removed
}

func (s *scenario) privateMarkers() privateMarkers {
	home, _ := os.UserHomeDir()
	host, _ := os.Hostname()
	user := os.Getenv("USERNAME")
	if user == "" {
		user = os.Getenv("USER")
	}
	tmp := os.TempDir()
	return privateMarkers{
		OwnedSessions:  s.owned,
		SeenSessionIDs: sortedKeys(s.seenIDs),
		SeenCwds:       sortedKeys(s.seenCwds),
		SeenTitles:     sortedKeys(s.seenTitles),
		ProjectDir:     s.projDir,
		ProjectDirLong: s.projDirLong,
		HomeDir:        home,
		HomeDirLong:    longPath(home),
		TempDir:        tmp,
		TempDirLong:    longPath(tmp),
		UserName:       user,
		HostName:       host,
	}
}

// redactConsole 让控制台输出不含本机路径与会话 ID。
func (s *scenario) redactConsole(text string) string {
	home, _ := os.UserHomeDir()
	pairs := []string{}
	for _, d := range []string{s.projDir, s.projDirLong} {
		if d != "" {
			pairs = append(pairs, d, "<项目目录>", strings.ReplaceAll(d, `\`, "/"), "<项目目录>")
		}
	}
	for _, d := range []string{home, longPath(home)} {
		if d != "" {
			pairs = append(pairs, d, "~", strings.ReplaceAll(d, `\`, "/"), "~")
		}
	}
	for id, label := range s.owned {
		pairs = append(pairs, id, "<会话"+label+">")
	}
	for id := range s.seenIDs {
		if _, ok := s.owned[id]; !ok {
			pairs = append(pairs, id, "<会话>")
		}
	}
	return strings.NewReplacer(pairs...).Replace(text)
}
