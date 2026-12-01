package adapter

// Feature: prism-plugin-kiro, Property 16: 会话列表分页完整与映射保真
// 覆盖：需求 8.1、8.2、8.3、8.4、8.5
//
// 随机生成被 nextCursor 切成多页的 session/list 结果：本机与 remote 会话混合，status 取 idle、in_progress、waiting_on_user、
// failed、未知值与空串，另让其中至多两个本机会话有插件发起的 Active_Turn（停在闸门处）。listSessions 必须读完全部分页，
// 恰好一次地返回每个 local 会话的 Hint，字段与映射一致，Active 当且仅当有插件的 Active_Turn 或 status 为 in_progress、
// waiting_on_user；全程只调用 session/list。D13 之后 Metadata 另带运行状态 status（Active 为 true 时为 running），Hub 据此显示。

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// propBSessionsCase 是一个随机的 session/list 结果。
type propBSessionsCase struct {
	PageSize int                   // session/list 的分页大小，0 表示不分页
	Specs    []fakeacp.SessionSpec // 预置的会话（含 remote）
	Turns    []int                 // 有插件发起 Active_Turn 的会话下标（都是本机会话）
}

func propBGenSessions(r *rand.Rand) propBSessionsCase {
	modes := []string{"vibe", "spec", "quick-spec", "bug-fix", "plan", "autonomous"}
	statuses := []string{"idle", "in_progress", "waiting_on_user", "failed", "paused", "", "IN_PROGRESS"}
	titles := []rune("甲乙丙丁戊 abcXYZ-_ 0123")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	n := r.Intn(12)
	c := propBSessionsCase{PageSize: r.Intn(6)}
	for i := 0; i < n; i++ {
		spec := fakeacp.SessionSpec{
			SessionID: fmt.Sprintf("sess_pb16-%d-%08x", i, r.Uint32()),
			Cwd:       fmt.Sprintf("/workspace/pb16/%s-%d", propBText(r, []rune("abc目录x"), 1, 6), i),
			Title:     "标题" + propBText(r, titles, 0, 10),
			UpdatedAt: base.Add(time.Duration(r.Int63n(int64(365*24*time.Hour)/int64(time.Millisecond))) * time.Millisecond).Format(time.RFC3339Nano),
			Status:    propBPick(r, statuses),
			Mode:      propBPick(r, modes),
		}
		if r.Intn(4) == 0 {
			spec.Source = "remote"
		} else if r.Intn(2) == 0 {
			spec.Source = "local"
		}
		c.Specs = append(c.Specs, spec)
		if spec.Source != "remote" && len(c.Turns) < 2 && r.Intn(4) == 0 {
			c.Turns = append(c.Turns, i)
		}
	}
	return c
}

func TestPropertyBSessionListPaginationAndMapping(t *testing.T) {
	propBCheck(t, 1601, propBGenSessions, func(t *testing.T, c propBSessionsCase) error {
		sc := &fakeacp.Scenario{Sessions: c.Specs, ListPageSize: c.PageSize}
		withTurn := map[string]bool{}
		for _, i := range c.Turns {
			id := c.Specs[i].SessionID
			withTurn[id] = true
			sc.Prompt.Rules = append(sc.Prompt.Rules, fakeacp.PromptRule{SessionID: id, Turn: fakeacp.TurnSpec{
				Steps: []fakeacp.Step{{Type: fakeacp.StepGate, Name: "pb16-gate"}},
			}})
		}
		h := harnessNew(t, sc)
		for _, i := range c.Turns {
			h.prompt(c.Specs[i].SessionID, "停在闸门处")
		}

		mark := h.mark()
		hints, err := h.a.ListSessions(h.reqCtx())
		if err != nil {
			return fmt.Errorf("listSessions 失败：%v", err)
		}
		// 只调用 session/list，并且读完全部分页（需求 8.1）。
		lists := 0
		for _, r := range h.requestsSince(mark) {
			if r.Method != kiro.MethodSessionList {
				return fmt.Errorf("listSessions 只应调用 session/list，Fake 还收到了 %s", r.Method)
			}
			lists++
		}
		wantPages := 1
		if c.PageSize > 0 && len(c.Specs) > 0 {
			wantPages = (len(c.Specs) + c.PageSize - 1) / c.PageSize
		}
		if lists != wantPages {
			return fmt.Errorf("%d 个会话、分页大小 %d：session/list 应调用 %d 次，实际 %d 次", len(c.Specs), c.PageSize, wantPages, lists)
		}
		for _, span := range h.log().Spans("") {
			if !withTurn[span.SessionID] { // 有插件 Turn 的会话是测试自己打开的
				return fmt.Errorf("listSessions 不应打开会话，Fake 记录了 %+v", span)
			}
		}

		// 恰好一次地返回每个 local 会话（需求 8.1、8.2、8.5）。
		var want []string
		for _, s := range c.Specs {
			if s.Source != "remote" {
				want = append(want, s.SessionID)
			}
		}
		var got []string
		byID := map[string]int{}
		for i, hint := range hints {
			got = append(got, hint.NativeSessionID)
			byID[hint.NativeSessionID] = i
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(want, got) {
			return fmt.Errorf("应恰好一次地返回全部本机会话 %v，实际为 %v", want, got)
		}
		for _, s := range c.Specs {
			if s.Source == "remote" {
				continue
			}
			hint := hints[byID[s.SessionID]]
			// 有插件 Turn 的会话，标题与 updatedAt 随 prompt 变化，以 Fake 记录的会话为准。
			if withTurn[s.SessionID] {
				info, _ := h.world.Session(s.SessionID)
				s.Title, s.UpdatedAt = info.Title, info.UpdatedAt
			}
			updated, err := time.Parse(time.RFC3339Nano, s.UpdatedAt)
			if err != nil {
				return err
			}
			if hint.PluginID != PluginID || hint.NativeThreadID != s.SessionID || hint.Cwd != s.Cwd || hint.Title != s.Title ||
				!hint.LastActivityAt.Equal(updated) {
				return fmt.Errorf("会话 %s 的映射不正确（需求 8.2）：%+v", s.SessionID, hint)
			}
			if hint.Metadata[sessionsMetaAgentMode] != s.Mode || hint.Metadata[sessionsMetaSource] != "local" {
				return fmt.Errorf("会话 %s 的 Metadata 应含 agent_mode=%s 与 source=local（需求 8.3），实际为 %v", s.SessionID, s.Mode, hint.Metadata)
			}
			wantActive := withTurn[s.SessionID] || s.Status == "in_progress" || s.Status == "waiting_on_user"
			if hint.Active != wantActive {
				return fmt.Errorf("会话 %s（status %q，插件 Turn %v）的 Active 应为 %v（需求 8.4），实际为 %v",
					s.SessionID, s.Status, withTurn[s.SessionID], wantActive, hint.Active)
			}
			wantStatus := ""
			if wantActive {
				wantStatus = statusRunning
			}
			if got := hint.Metadata[sessionsMetaStatus]; got != wantStatus {
				return fmt.Errorf("会话 %s 的 Metadata.status 应为 %q，实际为 %q", s.SessionID, wantStatus, got)
			}
		}
		return nil
	})
}
