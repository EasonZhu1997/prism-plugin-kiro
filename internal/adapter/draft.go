package adapter

// 本文件实现草稿流程与新建会话：adapter.openDraft、controlDraft 的处理函数、adapter.startDraftWithMessage 与
// adapter.startSessionWithMessage（任务 24.1；设计 PluginBridge Method Map、Detail_Snapshot、Session Lease Release 与 D11；
// 需求 9.6、12.1–12.14）。
//
// 草稿只存在于插件内存中（draftState）：openDraft 登记 DraftID、Cwd、创建时间与用户明确的选择，不发 ACP 请求，也不创建
// 会话。草稿控件由 detail.go 的 catalogControls 以最近一次 Option_Catalog（SessionManager.LatestCatalog；尚无目录时为零值
// 目录，省略全部选项与切换动作）与草稿当前的选择生成，Vibe/Spec 的 plan_mode 与 Detail_Snapshot 用同一份映射（D4）。
// controlDraft 只接受目录中存在的目标，plan.set 记为 planModeTarget 映射后的 modeId；用户没有选择的项不出现在 _meta.kiro 中。
//
// 推理强度按模型公布（Kiro CLI 3.7.1 实测：当前模型支持时 configOptions 才有 effortLevel），而最近一次目录随任何会话的
// config_option_update 变化，其中的 effortLevel 只说明那份目录的当前模型有哪些取值。因此（D11）：
//   - 草稿的有效模型是用户在草稿中明确选择的模型，没有选择时为最近一次目录的当前模型。只有有效模型等于最近一次目录的
//     当前模型、且这份目录有 effortLevel 配置项时，草稿才提供推理强度的选项、当前值与 reasoning.switch（draftEffortOffered）；
//     不提供时 reasoning.switch 返回 control_target_stale:。
//   - 草稿的模型切换到另一个模型时，清除草稿中已选的推理强度。
//   - session/new 的 _meta.kiro 只带明确选择的 modeId 与 modelId（这两个已实测会被接受），从不带 effortLevel；选择的推理
//     强度在 session/new 之后、首条消息之前应用（下面的第 4 步）。
//
// 新建会话（两个 start 方法共用 draftLaunch）以 a.responseDeadline（28 秒，在注入的时钟上计时）为整个调用的期限，依次：
//  1. 校验：Cwd 为空、不是绝对路径或目录不存在时返回参数错误；首条消息经 attachmentPrompt 校验与组装。都在任何 ACP 请求
//     之前完成，不合格时不调用 session/new（需求 12.12、10.10、11.3–11.6）。
//  2. SessionManager.NewSession：_meta.kiro 只带草稿中明确选择的 modeId 与 modelId（需求 12.5、D11）。返回的使用计数从
//     session/new 开始由本次调用持有（需求 9.6）。新会话经 rememberSession 记下 cwd、暂定标题（首条消息的第一行）与来源
//     local，之后 cachedSession 能查到，事件的 native_session 与 session_hint 也有工作目录与标题。
//  3. 草稿选择了权限时，以 configId 为 autopilot 的 session/set_config_option 应用（需求 12.13）；失败时不发首条消息，释放
//     计数（计数归零即 session/close），返回中文错误（需求 12.14：避免在用户不知情时以 Autopilot 执行工具）。
//  4. 草稿选择了推理强度、且新会话的目录有 effortLevel 并包含该值时，以 configId 为 effortLevel 的
//     session/set_config_option 应用（draftApplyEffort，D11）。推理强度不是安全设置：新会话不支持该值或应用失败时只记一条
//     中文警告日志，首条消息照常发送。
//  5. promptAndAwaitAck 发出首条消息并等待受理（需求 12.6–12.8），随后释放第 2 步的计数：Turn 另有自己的计数，会话在首个
//     Turn 结束后关闭；首条消息没能发出时计数随即归零，会话立即关闭（设计 Session Lease Release）。
//
// 幂等（需求 12.9、12.10）：草稿在 session/new 成功之后绑定首条消息（PrismMessageID 与正文摘要 draftDigest）。之后同一
// 草稿的调用：同一条首条消息且已发出时不发任何请求，只按 Turn 是否已受理返回最新的可见性；同一条首条消息但没能发出（权限
// 应用失败、prompt 被拒或期限内没能写出）时以 session/list 记录的 cwd 重新加载该会话、再次应用权限与推理强度后发送；不同的
// 首条消息返回 draft_stale。草稿不存在或创建超过 a.draftTTL（30 分钟）同样返回 draft_stale。startSessionWithMessage 按
// PrismMessageID、Cwd 与正文摘要记录同样的进度，Hub 以同一条首条消息重试时复用已建会话与已发消息，不会建出第二个会话。
// 同一草稿（或同一条首条消息）的并发调用由每条记录的新建锁依次执行，锁覆盖整个新建流程；draftState.mu 只在读写记录时
// 短暂持有，持有期间不调用其他组的函数，也不发 ACP 请求。
//
// 过期清理：每次 openDraft 与 startSessionWithMessage 登记新记录之前，删除创建超过 a.draftTTL、且没有调用正在使用的记录；
// 访问到已过期的草稿时同样删除它。清理只丢弃插件的记录，不影响已经发出的 Turn（由 SessionManager 跟踪到结束）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// 错误消息中的操作名（“<操作>失败：……”）。
const (
	draftWhatNew    = "新建 Kiro 会话"
	draftWhatReopen = "重新打开新建的 Kiro 会话"
	draftWhatStart  = "开始新会话"
)

// 回执、可见性与错误的中文说明。
const (
	draftDetailAcked    = "Kiro 已受理新会话的首条消息，正在处理"
	draftDetailNotAcked = "Kiro 尚未确认收到新会话的首条消息，插件会继续跟踪这次任务"
	draftDetailEnded    = "Kiro 没有受理新会话的首条消息"
	draftEvidenceFormat = "Kiro 已受理新会话的首条消息（Run_ID %s）"
	// draftMsgNotSent 接在权限应用失败的原因之后（需求 12.14）。
	draftMsgNotSent = "首条消息没有发送，新建的会话已关闭，可以稍后重试"
	// draftMsgBusy 是新建流程进行中时 controlDraft 的错误：不含 draft_stale，Hub 不会因此把草稿标为失效。
	draftMsgBusy = "该草稿正在新建会话，请等这次请求结束后再修改选择"
)

// 新会话记录的取值。
const (
	// draftTitleRunes 是新会话暂定标题的字符上限；draftTitleDefault 是首条消息没有文本时的暂定标题。Kiro 稍后由首条消息
	// 生成自己的标题，之后的 session/list 以它为准。
	draftTitleRunes   = 50
	draftTitleDefault = "新建的 Kiro 会话"
	// draftSourceLocal 是新会话的来源（session/list 的 _meta.kiro.source）。
	draftSourceLocal = "local"
)

// 草稿控件中切换动作列表的键（plan.set 在 plan_mode.actions 中）。
const draftControlsActionsKey = "actions"

// 日志消息（中文常量，会话 ID 放在 session_id 字段，错误经 errField 记录）。
const (
	draftLogNewFailed        redact.Message = "新建 Kiro 会话失败"
	draftLogReopenFailed     redact.Message = "重新打开新建的 Kiro 会话失败，首条消息没有发送"
	draftLogPermissionFailed redact.Message = "应用草稿中的权限选择失败，首条消息没有发送，已释放新建的会话"
	// 推理强度不是安全设置，下面两种情况都照常发送首条消息（D11）；推理强度的取值放在 effort_level 字段。
	draftLogEffortUnsupported redact.Message = "新会话不支持草稿中选择的推理强度，未应用，首条消息照常发送"
	draftLogEffortFailed      redact.Message = "应用草稿中选择的推理强度失败，首条消息照常发送"
	draftLogNotSent           redact.Message = "新建会话的首条消息没有发出，已释放该会话"
	draftLogStarted           redact.Message = "已新建 Kiro 会话并发出首条消息"
)

// draftState 是草稿组的状态：按 DraftID 的草稿，以及 startSessionWithMessage 的幂等记录（按 draftStartKey）。mu 保护
// 两个表与各记录中注明的字段，只在本组的方法中短暂持有。
type draftState struct {
	mu     sync.Mutex
	drafts map[string]*draftEntry
	starts map[string]*draftEntry
}

func newDraftState() *draftState {
	return &draftState{drafts: map[string]*draftEntry{}, starts: map[string]*draftEntry{}}
}

// draftEntry 是一个草稿，或 startSessionWithMessage 的一次新建。
type draftEntry struct {
	key       string    // DraftID，或 draftStartKey 的结果（PrismMessageID 为空的新建不登记，key 为空）
	cwd       string    // 草稿为 openDraft 的 Cwd（去掉首尾空白，开始时再校验）；新建为校验后的 Cwd
	createdAt time.Time // 登记时 a.now() 的值，按 a.draftTTL 判断是否过期
	// lock 是新建锁（容量 1）：同一草稿或同一条首条消息的并发调用依次执行整个新建流程。
	lock chan struct{}

	// 以下字段由 draftState.mu 保护。
	sel   controlSelection // 用户在草稿中明确的选择；startSessionWithMessage 为空
	start *draftStart      // 绑定的首条消息：草稿在 session/new 成功后绑定，新建在登记时就绑定
	busy  bool             // 有调用正持有 lock：controlDraft 返回 draftMsgBusy，清理时跳过
}

// draftStart 是绑定了首条消息的新建进度。messageID、digest、cwd 与 sel 创建后不再改变；其余字段只在持有所属
// draftEntry 的 lock 时读写（新建锁的获取与释放保证下一个持有者看到之前的写入）。
type draftStart struct {
	messageID string           // 首条消息的 PrismMessageID
	digest    string           // 首条消息的正文摘要（draftDigest）
	cwd       string           // 传给 session/new 的工作目录（已校验）
	sel       controlSelection // 开始时草稿的选择

	sessionID string                   // session/new 成功后非空
	turn      *kiro.Turn               // 首条消息写出后非空
	receipt   pluginbridge.SendReceipt // promptAndAwaitAck 返回的回执
}

// expired 报告记录是否已创建超过 ttl。
func (e *draftEntry) expired(now time.Time, ttl time.Duration) bool {
	return now.Sub(e.createdAt) > ttl
}

// acquire 取得 e 的新建锁；ctx 先结束时返回 ctx 的错误。
func (e *draftEntry) acquire(ctx context.Context) error {
	select {
	case e.lock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// draftProblem 是草稿不能继续使用的原因，由 draftProblemError 转为返回给 Hub 的错误（在 draftState.mu 之外构造）。
type draftProblem int

const (
	draftOK           draftProblem = iota
	draftMissing                   // 草稿不存在（从未打开，或已被清理）
	draftExpired                   // 草稿创建超过 a.draftTTL
	draftStarted                   // 草稿已用首条消息开始（会话已经建好）
	draftOtherMessage              // 草稿已用不同的首条消息开始
	draftBusy                      // 草稿正在新建会话
)

// open 登记草稿 id 并返回它的 Cwd 与选择：先清理过期记录；同一 DraftID 的草稿仍有效且尚未开始时原样返回（Hub 重试
// openDraft），已经开始或正在新建时返回 draftStarted。
func (s *draftState) open(id, cwd string, now time.Time, ttl time.Duration) (string, controlSelection, draftProblem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now, ttl)
	if e := s.drafts[id]; e != nil {
		if e.start != nil || e.busy {
			return "", controlSelection{}, draftStarted
		}
		return e.cwd, e.sel, draftOK
	}
	s.drafts[id] = &draftEntry{key: id, cwd: cwd, createdAt: now, lock: make(chan struct{}, 1)}
	return cwd, controlSelection{}, draftOK
}

// control 在草稿 id 尚未开始时以 apply 修改它的选择（apply 为 nil 时不修改），返回草稿的 Cwd 与修改后的选择。apply 在
// 选择的副本上修改，返回错误时选择保持不变，错误作为最后一个返回值交给调用方；草稿不能使用时不调用 apply。
func (s *draftState) control(id string, now time.Time, ttl time.Duration, apply func(*controlSelection) error) (string, controlSelection, draftProblem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, p := s.draftLocked(id, now, ttl)
	switch {
	case p != draftOK:
		return "", controlSelection{}, p, nil
	case e.start != nil:
		return "", controlSelection{}, draftStarted, nil
	case e.busy:
		return "", controlSelection{}, draftBusy, nil
	}
	if apply != nil {
		next := e.sel
		if err := apply(&next); err != nil {
			return e.cwd, e.sel, draftOK, err
		}
		e.sel = next
	}
	return e.cwd, e.sel, draftOK, nil
}

// lookupDraft 返回仍有效的草稿 id。
func (s *draftState) lookupDraft(id string, now time.Time, ttl time.Duration) (*draftEntry, draftProblem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draftLocked(id, now, ttl)
}

// draftLocked 返回草稿 id；不存在时为 draftMissing，已过期时删除它（没有调用正在使用时）并返回 draftExpired。调用方持有 mu。
func (s *draftState) draftLocked(id string, now time.Time, ttl time.Duration) (*draftEntry, draftProblem) {
	e := s.drafts[id]
	if e == nil {
		return nil, draftMissing
	}
	if e.expired(now, ttl) {
		if !e.busy {
			delete(s.drafts, id)
		}
		return nil, draftExpired
	}
	return e, draftOK
}

// claimDraft 在持有 e 的新建锁之后调用：确认草稿仍有效，首条消息与已绑定的一致，然后把 e 标为正在新建，返回已绑定的
// 进度（尚未绑定时为 nil）与此刻草稿的 Cwd 和选择。
func (s *draftState) claimDraft(e *draftEntry, now time.Time, ttl time.Duration, messageID, digest string) (*draftStart, string, controlSelection, draftProblem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drafts[e.key] != e {
		return nil, "", controlSelection{}, draftMissing
	}
	if e.expired(now, ttl) {
		delete(s.drafts, e.key)
		return nil, "", controlSelection{}, draftExpired
	}
	if st := e.start; st != nil && (st.messageID != messageID || st.digest != digest) {
		return nil, "", controlSelection{}, draftOtherMessage
	}
	e.busy = true
	return e.start, e.cwd, e.sel, draftOK
}

// sessionEntry 返回 startSessionWithMessage 的记录：PrismMessageID 为空时返回不登记的新记录（不做幂等）；否则先清理过期
// 记录，再返回同一 PrismMessageID、Cwd 与正文摘要的有效记录，没有时登记一个新的。新记录登记时就绑定首条消息。
func (s *draftState) sessionEntry(messageID, cwd, digest string, now time.Time, ttl time.Duration) *draftEntry {
	fresh := &draftEntry{cwd: cwd, createdAt: now, lock: make(chan struct{}, 1),
		start: &draftStart{messageID: messageID, digest: digest, cwd: cwd}}
	if messageID == "" {
		return fresh
	}
	key := draftStartKey(messageID, cwd, digest)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now, ttl)
	if e := s.starts[key]; e != nil && !e.expired(now, ttl) {
		return e
	}
	fresh.key = key
	s.starts[key] = fresh
	return fresh
}

// claimStart 在持有 e 的新建锁之后调用：把 e 标为正在新建，返回它的进度。
func (s *draftState) claimStart(e *draftEntry) *draftStart {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.busy = true
	return e.start
}

// bind 把首条消息绑定到草稿（session/new 成功之后）；已经绑定时不变。
func (s *draftState) bind(e *draftEntry, st *draftStart) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.start == nil {
		e.start = st
	}
}

// finish 结束一次新建流程：清除正在新建的标记，释放 e 的新建锁。
func (s *draftState) finish(e *draftEntry) {
	s.mu.Lock()
	e.busy = false
	s.mu.Unlock()
	<-e.lock
}

// pruneLocked 删除创建超过 ttl、且没有调用正在使用的草稿与新建记录。调用方持有 mu。
func (s *draftState) pruneLocked(now time.Time, ttl time.Duration) {
	for _, table := range []map[string]*draftEntry{s.drafts, s.starts} {
		for key, e := range table {
			if !e.busy && e.expired(now, ttl) {
				delete(table, key)
			}
		}
	}
}

// OpenDraft 实现 adapter.openDraft（需求 12.1、12.2）：登记草稿，返回 DraftID、Cwd（请求的 Cwd 去掉首尾空白，开始时再
// 校验）与草稿控件（draftControls）。不发 ACP 请求，不启动 Kiro CLI，也不创建会话。同一 DraftID 的草稿仍有效且尚未开始时
// 返回它当前的控件；已经开始时返回 draft_stale。DraftID 为空时返回参数错误。
func (a *Adapter) OpenDraft(ctx context.Context, req pluginbridge.DraftOpenRequest) (pluginbridge.DraftOpenResult, error) {
	id := strings.TrimSpace(req.DraftID)
	if id == "" {
		return pluginbridge.DraftOpenResult{}, invalidParams("打开草稿的请求缺少 DraftID")
	}
	cwd, sel, p := a.drafts.open(id, strings.TrimSpace(req.Cwd), a.now(), a.draftTTL)
	if p != draftOK {
		return pluginbridge.DraftOpenResult{}, a.draftProblemError(p)
	}
	cat, _ := a.sm.LatestCatalog()
	return pluginbridge.DraftOpenResult{DraftID: id, Cwd: cwd, Controls: draftControls(cat, sel), DraftFingerprint: id}, nil
}

// StartDraftWithMessage 实现 adapter.startDraftWithMessage（需求 12.5–12.10、12.13、12.14、9.6，D11）：以草稿的 Cwd 新建
// 会话，_meta.kiro 只带草稿中明确选择的 modeId 与 modelId，选择了权限与推理强度时在首条消息之前应用，再发出首条消息（流程
// 与幂等规则见文件开头）。返回新会话的 NativeSession、回执与可见性：受理时 Visible 为 true；期限内没有受理时 Visible 为 false，
// Turn 继续跟踪。草稿不存在、创建超过 a.draftTTL 或已用不同的首条消息开始时返回 draft_stale；DraftID 或 PrismMessageID 为空、
// Cwd 无效、消息不合格时返回参数错误，都不调用 session/new。
func (a *Adapter) StartDraftWithMessage(ctx context.Context, req pluginbridge.StartDraftWithMessageRequest) (pluginbridge.StartSessionWithMessageResult, error) {
	id := strings.TrimSpace(req.DraftID)
	if id == "" {
		return pluginbridge.StartSessionWithMessageResult{}, invalidParams("开始草稿的请求缺少 DraftID")
	}
	messageID := strings.TrimSpace(req.Message.PrismMessageID)
	if messageID == "" {
		return pluginbridge.StartSessionWithMessageResult{}, invalidParams("开始草稿的请求缺少首条消息的 PrismMessageID")
	}
	ctx, cancel := a.withTimeout(ctx, a.responseDeadline)
	defer cancel()

	e, p := a.drafts.lookupDraft(id, a.now(), a.draftTTL)
	if p != draftOK {
		return pluginbridge.StartSessionWithMessageResult{}, a.draftProblemError(p)
	}
	if err := e.acquire(ctx); err != nil {
		return pluginbridge.StartSessionWithMessageResult{}, a.mapError(err, draftWhatStart)
	}
	defer a.drafts.finish(e)
	digest := draftDigest(req.Message)
	st, cwd, sel, p := a.drafts.claimDraft(e, a.now(), a.draftTTL, messageID, digest)
	if p != draftOK {
		return pluginbridge.StartSessionWithMessageResult{}, a.draftProblemError(p)
	}
	if st == nil {
		if attachmentMessageEmpty(req.Message.Text, req.Message.Attachments) {
			return pluginbridge.StartSessionWithMessageResult{}, attachmentErrEmptyMessage
		}
		checked, err := a.draftCheckCwd(cwd)
		if err != nil {
			return pluginbridge.StartSessionWithMessageResult{}, err
		}
		st = &draftStart{messageID: messageID, digest: digest, cwd: checked, sel: sel}
	}
	return a.draftLaunch(ctx, e, st, req.Message)
}

// StartSessionWithMessage 实现 adapter.startSessionWithMessage（需求 12.6–12.8、12.11、12.12、9.6）：Cwd 为空、不是绝对路径
// 或目录不存在时返回参数错误，不调用 session/new；否则以请求的 Cwd 新建会话（不带 _meta.kiro）并发送首条消息，返回规则同
// StartDraftWithMessage。同一 PrismMessageID、Cwd 与首条消息的重复调用复用已建会话与已发消息，返回最新的可见性。
func (a *Adapter) StartSessionWithMessage(ctx context.Context, req pluginbridge.StartSessionWithMessageRequest) (pluginbridge.StartSessionWithMessageResult, error) {
	cwd, err := a.draftCheckCwd(req.Cwd)
	if err != nil {
		return pluginbridge.StartSessionWithMessageResult{}, err
	}
	if attachmentMessageEmpty(req.Message.Text, req.Message.Attachments) {
		return pluginbridge.StartSessionWithMessageResult{}, attachmentErrEmptyMessage
	}
	ctx, cancel := a.withTimeout(ctx, a.responseDeadline)
	defer cancel()

	e := a.drafts.sessionEntry(strings.TrimSpace(req.Message.PrismMessageID), cwd, draftDigest(req.Message), a.now(), a.draftTTL)
	if err := e.acquire(ctx); err != nil {
		return pluginbridge.StartSessionWithMessageResult{}, a.mapError(err, draftWhatStart)
	}
	defer a.drafts.finish(e)
	return a.draftLaunch(ctx, e, a.drafts.claimStart(e), req.Message)
}

// controlDraftAction 执行草稿的 model.switch、reasoning.switch、permission.switch 与 plan.set（需求 12.3、12.4，D11），由
// control.go 的 ControlDraft 分发调用（action 已规范化）：目标值（targetOptionID、targetEnabled）在最近一次 Option_Catalog
// 中时记录选择（plan.set 记为 planModeTarget 映射后的 modeId）并返回按同一份目录生成的控件，否则返回 staleTarget 并保持原
// 选择。model.switch 换到另一个模型时一并清除已选的推理强度；草稿此刻不提供推理强度时 reasoning.switch 返回 staleTarget
// （draftTarget）。草稿不存在、已过期或已经开始时返回 draftStale，正在新建会话时返回不含 draft_stale 的中文错误。不发 ACP
// 请求。
func (a *Adapter) controlDraftAction(ctx context.Context, req pluginbridge.DraftControlRequest, action string) (pluginbridge.DraftControlResult, error) {
	id := strings.TrimSpace(req.DraftID)
	if id == "" {
		return pluginbridge.DraftControlResult{}, invalidParams("草稿控制请求缺少 DraftID")
	}
	cat, _ := a.sm.LatestCatalog()
	apply, targetErr := draftTarget(cat, action, req.Target)
	cwd, sel, p, applyErr := a.drafts.control(id, a.now(), a.draftTTL, apply)
	switch {
	case p != draftOK:
		return pluginbridge.DraftControlResult{}, a.draftProblemError(p)
	case targetErr != nil:
		return pluginbridge.DraftControlResult{}, targetErr
	case applyErr != nil:
		return pluginbridge.DraftControlResult{}, applyErr
	}
	return pluginbridge.DraftControlResult{DraftID: id, Cwd: cwd, Controls: draftControls(cat, sel)}, nil
}

// ---- 新建流程 ----

// draftLaunch 在持有 e 的新建锁时完成新建会话的其余步骤（见文件开头）：首条消息已经发出时不发请求，只返回最新的可见性；
// 否则组装首条消息、取得会话的使用计数（draftOpenSession）、按需应用权限与推理强度，再发出首条消息并释放计数。
func (a *Adapter) draftLaunch(ctx context.Context, e *draftEntry, st *draftStart, msg pluginbridge.InboundMessage) (pluginbridge.StartSessionWithMessageResult, error) {
	if st.turn != nil {
		return a.draftResult(st), nil
	}
	prompt, err := a.draftPromptBlocks(ctx, msg)
	if err != nil {
		return pluginbridge.StartSessionWithMessageResult{}, err
	}
	lease, cwd, err := a.draftOpenSession(ctx, e, st, msg.Text)
	if err != nil {
		return pluginbridge.StartSessionWithMessageResult{}, err
	}
	if value := st.sel.Autopilot; value != "" {
		if err := a.client.SetConfigOption(ctx, st.sessionID, kiro.ConfigIDAutopilot, value); err != nil {
			a.log.Warn(draftLogPermissionFailed, redact.String("session_id", st.sessionID), errField(err))
			a.draftRelease(ctx, lease)
			what := fmt.Sprintf("应用权限选择“%s”", draftPermissionLabel(value))
			return pluginbridge.StartSessionWithMessageResult{}, fmt.Errorf("%w；%s", a.mapError(err, what), draftMsgNotSent)
		}
	}
	if value := st.sel.EffortLevel; value != "" {
		a.draftApplyEffort(ctx, st.sessionID, value)
	}
	receipt, turn, err := a.promptAndAwaitAck(ctx, st.sessionID, cwd, prompt)
	a.draftRelease(ctx, lease)
	if err != nil {
		a.log.Warn(draftLogNotSent, redact.String("session_id", st.sessionID), errField(err))
		return pluginbridge.StartSessionWithMessageResult{}, err
	}
	st.turn, st.receipt = turn, receipt
	res := a.draftResult(st)
	a.log.Info(draftLogStarted, redact.String("session_id", st.sessionID), redact.String("run_id", turn.RunID()),
		redact.Bool("visible", res.Receipt.Visible))
	return res, nil
}

// draftOpenSession 为首条消息取得会话的使用计数，返回计数与发送 prompt 时使用的 cwd：
//   - 还没有会话时以 st 的 Cwd 与明确选择的模式和模型调用 session/new（推理强度不经 session/new 传入，D11），新会话经
//     rememberSession 记下，草稿随之绑定这条首条消息；
//   - 会话已经建好（之前首条消息没能发出，会话已关闭）时，以 session/list 记录的 cwd（sessionRecord，新会话出现在列表中
//     之前为 rememberSession 记下的 cwd）重新加载（需求 9.3）。
func (a *Adapter) draftOpenSession(ctx context.Context, e *draftEntry, st *draftStart, text string) (*kiro.SessionLease, string, error) {
	if st.sessionID != "" {
		cwd := st.cwd
		if rec, found, err := a.sessionRecord(ctx, st.sessionID); err == nil && found && rec.Cwd != "" {
			cwd = rec.Cwd
		}
		lease, err := a.sm.Acquire(ctx, st.sessionID, cwd)
		if err != nil {
			a.log.Warn(draftLogReopenFailed, redact.String("session_id", st.sessionID), errField(err))
			return nil, "", a.mapError(err, draftWhatReopen)
		}
		return lease, cwd, nil
	}
	// _meta.kiro 只带 modeId 与 modelId：Kiro 如何响应 session/new 中的 effortLevel 没有实测，选择的推理强度由
	// draftApplyEffort 在会话建好之后应用（D11）。
	cfg, lease, err := a.sm.NewSession(ctx, kiro.NewSessionParams{
		Cwd:     st.cwd,
		ModeID:  st.sel.Mode,
		ModelID: st.sel.Model,
	})
	if err != nil {
		a.log.Warn(draftLogNewFailed, errField(err))
		return nil, "", a.mapError(err, draftWhatNew)
	}
	st.sessionID = cfg.SessionID
	mode := ""
	if cat, ok := a.sm.Catalog(cfg.SessionID); ok {
		mode = cat.CurrentMode
	}
	a.rememberSession(kiro.SessionSummary{
		SessionID: cfg.SessionID,
		Cwd:       st.cwd,
		Title:     draftTitle(text),
		UpdatedAt: a.now().UTC(),
		AgentMode: mode,
		Source:    draftSourceLocal,
	})
	a.drafts.bind(e, st)
	return lease, st.cwd, nil
}

// draftRelease 释放新建流程持有的使用计数（计数归零即 session/close），并等待它完成或 ctx 结束：期限已到时释放在后台
// 完成，整个调用仍在期限内返回。
func (a *Adapter) draftRelease(ctx context.Context, lease *kiro.SessionLease) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		lease.Release()
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// draftApplyEffort 在首条消息之前应用草稿中选择的推理强度 value（D11）：新会话此刻的目录（a.sm.Catalog，取自 session/new 或
// 重新加载的响应）有 effortLevel 配置项且含 value 时，以 configId 为 effortLevel 的 session/set_config_option 应用。推理强度
// 不是安全设置：新会话不支持该值时不调用，应用失败时不重试，两种情况都只记一条中文警告日志（不含消息正文），调用方照常发送
// 首条消息（与权限不同，需求 12.14 只针对权限）。
func (a *Adapter) draftApplyEffort(ctx context.Context, sessionID, value string) {
	cat, _ := a.sm.Catalog(sessionID)
	if !draftOffers(cat.EffortLevel, value) {
		a.log.Warn(draftLogEffortUnsupported, redact.String("session_id", sessionID), redact.String("effort_level", value))
		return
	}
	if err := a.client.SetConfigOption(ctx, sessionID, kiro.ConfigIDEffortLevel, value); err != nil {
		a.log.Warn(draftLogEffortFailed, redact.String("session_id", sessionID), redact.String("effort_level", value), errField(err))
	}
}

// draftResult 返回已发出首条消息的新建结果：NativeSession 取会话记录（cachedSession，没有时用 st 的 Cwd），回执与
// VisibilityResult 的 Visible 都取 Turn 此刻是否已受理（需求 12.6、12.8、12.9）。首条消息没有单独的标记，Marker 取
// PrismMessageID，不回显正文；没有受理时 FailureReason 说明原因（Turn 已在受理之前结束时附它的中文原因）。
func (a *Adapter) draftResult(st *draftStart) pluginbridge.StartSessionWithMessageResult {
	info, ok := a.cachedSession(st.sessionID)
	if !ok || info.Cwd == "" {
		info = kiro.SessionSummary{SessionID: st.sessionID, Cwd: st.cwd}
	}
	visible := st.turn.IsAcked()
	receipt := st.receipt
	receipt.Visible = visible
	vis := pluginbridge.VisibilityResult{Visible: visible, Marker: st.messageID, CheckedAt: a.now().UTC()}
	record, ended := st.turn.Record()
	switch {
	case visible:
		receipt.Detail = draftDetailAcked
		vis.Evidence = fmt.Sprintf(draftEvidenceFormat, st.turn.RunID())
	case ended:
		reason := draftDetailEnded
		if strings.TrimSpace(record.Reason) != "" {
			reason += "：" + record.Reason
		}
		receipt.Detail, vis.FailureReason = reason, reason
	default:
		receipt.Detail, vis.FailureReason = draftDetailNotAcked, draftDetailNotAcked
	}
	return pluginbridge.StartSessionWithMessageResult{Session: nativeSessionOf(info), Receipt: receipt, Visibility: vis}
}

// ---- 本文件的辅助 ----

// draftControls 返回草稿控件：catalogControls 以 cat（最近一次 Option_Catalog，尚无目录时为零值目录）与草稿的选择 sel 生成
// 的字段（model_options、current_model、reasoning_options、current_reasoning、permission_options、current_permission、
// plan_mode），以及 actions 键下的切换动作。目录缺少的类别连同其切换动作一并省略；sel 中为空的项不显示当前值，Mode 为空时
// plan_mode.enabled 为 false（需求 12.1、12.2）。草稿此刻不提供推理强度时（draftEffortOffered 为 false，D11），先从 cat 的
// 副本中去掉 effortLevel 配置项再生成，reasoning_options、current_reasoning 与 reasoning.switch 因此都不出现。纯函数。
func draftControls(cat kiro.OptionCatalog, sel controlSelection) map[string]any {
	if !draftEffortOffered(cat, sel) {
		cat.EffortLevel = nil
	}
	controls, actions := catalogControls(cat, sel)
	controls[draftControlsActionsKey] = actions
	return controls
}

// draftEffectiveModel 返回草稿的有效模型（D11）：用户在草稿中明确选择的模型，没有选择时为目录 cat 的当前模型。
func draftEffectiveModel(cat kiro.OptionCatalog, sel controlSelection) string {
	if sel.Model != "" {
		return sel.Model
	}
	return draftCurrentModel(cat)
}

// draftCurrentModel 返回目录 cat 的当前模型（model 配置项的 currentValue）；目录没有模型配置项时为空串。
func draftCurrentModel(cat kiro.OptionCatalog) string {
	if cat.Model == nil {
		return ""
	}
	return cat.Model.CurrentValue
}

// draftEffortOffered 报告草稿此刻是否提供推理强度（D11）：目录 cat 有 effortLevel 配置项，且草稿的有效模型就是这份目录的
// 当前模型。effortLevel 的取值只属于目录的当前模型，其他模型是否支持推理强度、支持哪些取值，插件在切换之前无从得知。
func draftEffortOffered(cat kiro.OptionCatalog, sel controlSelection) bool {
	return cat.EffortLevel != nil && draftEffectiveModel(cat, sel) == draftCurrentModel(cat)
}

// draftTarget 校验 controlDraft 的目标（需求 12.3、12.4，D11），返回在草稿当前选择上记录该选择的函数：plan.set 的
// target.enabled 经 planModeTarget 映射为 modeId，目录中没有对应模式时返回 staleTarget，没有布尔值 enabled 时返回参数错误；
// 其余动作的 target.option_id 必须是目录中对应配置项（model、effortLevel 或 autopilot）的取值，否则返回 staleTarget（目录
// 缺少该配置项时同样）。返回的函数按草稿当前的选择继续判断：model.switch 的目标不是草稿此刻的有效模型时一并清除已选的推理
// 强度；草稿此刻不提供推理强度（draftEffortOffered 为 false）时 reasoning.switch 返回 staleTarget，选择不变。
// 纯函数，不读写草稿。
func draftTarget(cat kiro.OptionCatalog, action string, target any) (func(*controlSelection) error, error) {
	if action == actionPlanSet {
		enabled, ok := targetEnabled(target)
		if !ok {
			return nil, invalidParams("plan.set 的目标缺少布尔值 enabled")
		}
		mode, ok := planModeTarget(cat, enabled)
		if !ok {
			return nil, staleTarget("Kiro 没有公布%s，无法在草稿中选择", draftPlanModeName(enabled))
		}
		return func(sel *controlSelection) error {
			sel.Mode = mode
			return nil
		}, nil
	}
	configID, _ := switchConfigID(action)
	value := targetOptionID(target)
	if !draftOffers(draftCatalogOption(cat, configID), value) {
		return nil, staleTarget("%s 的目标“%s”不在 Kiro 公布的选项中，请重新打开草稿后再选择", action, truncateText(value, 100))
	}
	switch configID {
	case kiro.ConfigIDModel:
		return func(sel *controlSelection) error {
			if value != draftEffectiveModel(cat, *sel) {
				sel.EffortLevel = ""
			}
			sel.Model = value
			return nil
		}, nil
	case kiro.ConfigIDEffortLevel:
		return func(sel *controlSelection) error {
			if !draftEffortOffered(cat, *sel) {
				return staleTarget("Kiro 没有公布草稿所选模型“%s”的推理强度，%s 的目标“%s”不可用，请在新会话建好后再切换推理强度",
					truncateText(sel.Model, 100), action, truncateText(value, 100))
			}
			sel.EffortLevel = value
			return nil
		}, nil
	default:
		return func(sel *controlSelection) error {
			sel.Autopilot = value
			return nil
		}, nil
	}
}

// draftCatalogOption 返回目录中 configId 为 configID 的配置项；没有时为 nil。
func draftCatalogOption(cat kiro.OptionCatalog, configID string) *kiro.ConfigOption {
	switch configID {
	case kiro.ConfigIDModel:
		return cat.Model
	case kiro.ConfigIDEffortLevel:
		return cat.EffortLevel
	case kiro.ConfigIDAutopilot:
		return cat.Autopilot
	}
	return nil
}

// draftOffers 报告配置项是否有取值 value（value 为空时为 false）。
func draftOffers(o *kiro.ConfigOption, value string) bool {
	if o == nil || value == "" {
		return false
	}
	for _, v := range o.Options {
		if v.Value == value {
			return true
		}
	}
	return false
}

// draftPlanModeName 返回 plan.set 目标对应的模式说明，用于目标过期的错误。
func draftPlanModeName(enabled bool) string {
	if enabled {
		return "Spec 模式（spec 或 quick-spec）"
	}
	return "Vibe 模式（vibe）"
}

// draftPermissionLabel 返回 Autopilot_Setting 取值的显示名（需求 18.15）：on 与 off 用固定中文标签，其他取值原样返回。
func draftPermissionLabel(value string) string {
	switch value {
	case "on":
		return permissionLabelOn
	case "off":
		return permissionLabelOff
	}
	return value
}

// draftCheckCwd 校验新建会话的工作目录（需求 12.12）：去掉首尾空白后不能为空，必须是绝对路径，并且是存在的目录。返回
// filepath.Clean 之后的路径；不合格时返回参数错误（路径经脱敏），调用方不再调用 session/new。只读本地文件系统。
func (a *Adapter) draftCheckCwd(raw string) (string, error) {
	cwd := strings.TrimSpace(raw)
	if cwd == "" {
		return "", invalidParams("新建会话需要工作目录（Cwd），请选择一个本机文件夹")
	}
	if !filepath.IsAbs(cwd) {
		return "", invalidParams("新建会话的工作目录必须是绝对路径：%s", a.red.Text(cwd))
	}
	cwd = filepath.Clean(cwd)
	info, err := os.Stat(cwd)
	if err != nil {
		return "", invalidParams("新建会话的工作目录不存在或无法访问：%s", a.red.Text(cwd))
	}
	if !info.IsDir() {
		return "", invalidParams("新建会话的工作目录不是文件夹：%s", a.red.Text(cwd))
	}
	return cwd, nil
}

// draftPromptBlocks 校验首条消息并组装 session/prompt 的内容块（需求 10.10、11.1–11.6），规则与 send 相同：图片 prompt
// 能力取 Kiro 已收到的 Initialize_Result；Kiro CLI 尚未完成 initialize 而消息带附件时，先按支持图片校验全部附件（只读
// 本地文件），再经 EnsureStarted 得知能力。消息不合格时返回 *attachmentError，不发任何请求。
func (a *Adapter) draftPromptBlocks(ctx context.Context, msg pluginbridge.InboundMessage) ([]kiro.ContentBlock, error) {
	init, initialized := a.client.Initialized()
	if len(msg.Attachments) == 0 || initialized {
		return attachmentPrompt(msg.Text, msg.Attachments, initialized && init.SupportsImagePrompt())
	}
	blocks, err := attachmentPrompt(msg.Text, msg.Attachments, true)
	if err != nil {
		return nil, err
	}
	if init, err = a.client.EnsureStarted(ctx); err != nil {
		return nil, a.mapError(err, draftWhatNew)
	}
	if !init.SupportsImagePrompt() {
		// 附件已通过 MIME 类型检查，attachmentPrompt 在读取文件之前就返回“未声明图片 prompt 能力”的错误。
		return attachmentPrompt(msg.Text, msg.Attachments, false)
	}
	return blocks, nil
}

// draftDigest 返回首条消息的摘要：文本与各附件的名称和 MIME 类型（attachmentMetadata，不含本地路径：Hub 每次重试都重新
// 物化附件）的 SHA-256。用来判断重复调用是否是同一条首条消息，不保存正文。
func draftDigest(msg pluginbridge.InboundMessage) string {
	h := sha256.New()
	h.Write([]byte(msg.Text))
	for _, m := range attachmentMetadata(msg.Attachments) {
		fmt.Fprintf(h, "\x00%v\x00%v", m["name"], m["mime_type"])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// draftStartKey 返回 startSessionWithMessage 的幂等键。
func draftStartKey(messageID, cwd, digest string) string {
	return messageID + "\x00" + cwd + "\x00" + digest
}

// draftTitle 返回新会话的暂定标题：首条消息第一个非空行（连续空白合并为一个空格），至多 draftTitleRunes 个字符；没有文本时
// 为 draftTitleDefault。
func draftTitle(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if line = strings.Join(strings.Fields(line), " "); line != "" {
			return truncateText(line, draftTitleRunes)
		}
	}
	return draftTitleDefault
}

// draftProblemError 把草稿不能继续使用的原因转为返回给 Hub 的错误：draftBusy 为不含 draft_stale 的中文错误，其余为
// draftStale（Hub 据此把草稿标为失效，需求 12.10）。
func (a *Adapter) draftProblemError(p draftProblem) error {
	switch p {
	case draftMissing:
		return draftStale("草稿不存在或已失效，请重新新建会话")
	case draftExpired:
		return draftStale("草稿创建已超过 %s，请重新新建会话", draftDurationText(a.draftTTL))
	case draftStarted:
		return draftStale("草稿已经开始新建会话，不能再修改或重新打开")
	case draftOtherMessage:
		return draftStale("草稿已用另一条首条消息开始新建会话，请重新新建会话")
	case draftBusy:
		return newHubError("", draftMsgBusy, nil)
	}
	return nil
}

// draftDurationText 返回有效期的中文写法：整分钟为“30 分钟”，否则为 time.Duration 的写法。
func draftDurationText(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%d 分钟", int64(d/time.Minute))
	}
	return d.String()
}
