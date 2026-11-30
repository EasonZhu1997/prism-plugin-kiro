package adapter

// 本文件测试 sessions.go 的会话记录缓存与跨组函数（任务 18.1）：sessionsState 的先后规则、refreshSessionList、
// cachedSession、sessionRecord、rememberSession、forgetSession、nativeSessionOf，以及会话到 NativeSessionHint 的映射、
// Active 判定与 Metadata 的运行状态 status。测试辅助以 sessionsTest 开头。

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"sync"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// sessionsTestRec 返回一个本机会话记录。
func sessionsTestRec(id, title string) kiro.SessionSummary {
	return kiro.SessionSummary{SessionID: id, Cwd: "/workspace/" + id, Title: title, Source: "local", Status: "idle"}
}

// sessionsTestTitle 返回缓存中会话的标题；没有记录时 ok 为 false。
func sessionsTestTitle(s *sessionsState, id string) (string, bool) {
	rec, ok := s.get(id)
	return rec.Title, ok
}

// sessionsTestEdits 返回 sessionsState 中尚未被读取结果取代的变化数。
func sessionsTestEdits(s *sessionsState) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.edits)
}

// 覆盖：需求 9.3（加载所需的 cwd 取自最新的 session/list 记录。会话记录缓存的先后规则：先开始的读取后完成时不覆盖新
// 结果；读取开始之后的 rememberSession 与 forgetSession 叠加在读取结果之上，之前的被读取结果取代；新建、尚未出现在列表
// 中的会话一直保留，直到出现在列表中（之后以列表为准）或被移除；同一会话重复出现时取第一项；变化被取代后不再保留）
func TestSessionsStateOrdering(t *testing.T) {
	const a, b, c, fresh, fresh2 = "sess_a", "sess_b", "sess_c", "sess_new", "sess_new-2"
	s := newSessionsState()
	if _, ok := s.get(a); ok {
		t.Fatal("还没有读取时缓存应为空")
	}

	r1, r2 := s.begin(), s.begin()
	if !s.apply(r2, []kiro.SessionSummary{sessionsTestRec(a, "新"), sessionsTestRec(b, "b")}) {
		t.Fatal("最新开始的读取应写入缓存")
	}
	if s.apply(r1, []kiro.SessionSummary{sessionsTestRec(a, "旧"), sessionsTestRec(c, "c")}) {
		t.Error("先开始、后完成的读取不应写入缓存")
	}
	if title, _ := sessionsTestTitle(s, a); title != "新" {
		t.Errorf("先开始的读取覆盖了新结果：标题为 %q", title)
	}
	if _, ok := s.get(c); ok {
		t.Error("没有写入缓存的读取结果不应可见")
	}

	r3 := s.begin()
	s.remember(sessionsTestRec(a, "改名"))
	s.forget(b)
	s.apply(r3, []kiro.SessionSummary{sessionsTestRec(a, "新"), sessionsTestRec(b, "b")})
	if title, _ := sessionsTestTitle(s, a); title != "改名" {
		t.Errorf("读取开始之后的 rememberSession 应保留在结果之上，标题为 %q", title)
	}
	if _, ok := s.get(b); ok {
		t.Error("读取开始之后的 forgetSession 应保留在结果之上")
	}

	r4 := s.begin()
	s.apply(r4, []kiro.SessionSummary{sessionsTestRec(a, "列表标题"), sessionsTestRec(b, "b")})
	if title, _ := sessionsTestTitle(s, a); title != "列表标题" {
		t.Errorf("读取开始之前的变化应被读取结果取代，标题为 %q", title)
	}
	if _, ok := s.get(b); !ok {
		t.Error("forgetSession 之后开始的读取仍包含该会话时，应以列表为准")
	}

	s.remember(sessionsTestRec(fresh, ""))
	r5 := s.begin()
	s.apply(r5, []kiro.SessionSummary{sessionsTestRec(a, "列表标题"), sessionsTestRec(b, "b")})
	if _, ok := s.get(fresh); !ok {
		t.Error("新建、尚未出现在列表中的会话应在读取之后继续保留")
	}
	r6 := s.begin()
	s.apply(r6, []kiro.SessionSummary{sessionsTestRec(a, "列表标题"), sessionsTestRec(b, "b"), sessionsTestRec(fresh, "Kiro 生成的标题")})
	if title, _ := sessionsTestTitle(s, fresh); title != "Kiro 生成的标题" {
		t.Errorf("新建的会话出现在列表中后应以列表为准，标题为 %q", title)
	}
	r7 := s.begin()
	s.apply(r7, []kiro.SessionSummary{sessionsTestRec(a, "列表标题"), sessionsTestRec(b, "b")})
	if _, ok := s.get(fresh); ok {
		t.Error("出现过的会话从列表中消失后应从缓存中移除")
	}

	s.remember(sessionsTestRec(fresh2, ""))
	s.forget(fresh2)
	if _, ok := s.get(fresh2); ok {
		t.Error("forgetSession 应移除尚未出现在列表中的会话")
	}
	r8 := s.begin()
	s.apply(r8, []kiro.SessionSummary{sessionsTestRec(a, "列表标题"), sessionsTestRec(a, "重复的条目"), sessionsTestRec(b, "b")})
	if _, ok := s.get(fresh2); ok {
		t.Error("被移除的会话不应因读取而恢复")
	}
	if title, _ := sessionsTestTitle(s, a); title != "列表标题" {
		t.Errorf("同一会话出现多次时应保留第一次出现的条目，标题为 %q", title)
	}
	if n := sessionsTestEdits(s); n != 0 {
		t.Errorf("变化都被读取结果取代之后不应再保留，仍有 %d 项", n)
	}

	s.remember(kiro.SessionSummary{})
	s.forget("")
	if _, ok := s.get(""); ok || sessionsTestEdits(s) != 0 {
		t.Error("空的会话 ID 应被忽略")
	}
}

// 覆盖：需求 9.3、8.10（加载所需的 cwd 取自 session/list 的记录：cachedSession 只查缓存、不发请求；sessionRecord 先查
// 缓存，没有再读一次 session/list，会话不存在时 found 为 false、err 为 nil；rememberSession 写入的新建会话在读取之后
// 仍可查到，覆盖已有记录；refreshSessionList 用 Kiro 的结果替换缓存；forgetSession 之后 sessionRecord 重新读取）
func TestSessionsCacheFunctions(t *testing.T) {
	const s1, s2, missing, fresh = "sess_sessions-cache-1", "sess_sessions-cache-2", "sess_sessions-cache-missing", "sess_sessions-cache-new"
	h := harnessNew(t, harnessSessionScenario(s1, s2))
	countList := func(mark int64) int { return sessionsTestOnlyList(t, h, mark, "会话记录缓存") }

	mark := h.mark()
	if _, ok := h.a.cachedSession(s1); ok {
		t.Fatal("还没有读取 session/list 时 cachedSession 应查不到记录")
	}
	if n := countList(mark); n != 0 {
		t.Fatalf("cachedSession 不应发请求，Fake 收到了 %d 次 session/list", n)
	}

	rec, found, err := h.a.sessionRecord(h.reqCtx(), s1)
	info, _ := h.world.Session(s1)
	if err != nil || !found || rec.SessionID != s1 || rec.Cwd != info.Cwd || rec.Title != info.Title || rec.AgentMode != info.Mode {
		t.Fatalf("sessionRecord 应返回 session/list 中的记录：%+v（found=%v，err=%v），Fake 中为 %+v", rec, found, err, info)
	}
	if n := countList(mark); n != 1 {
		t.Errorf("缓存中没有记录时 sessionRecord 应读一次 session/list，实际 %d 次", n)
	}
	mark = h.mark()
	rec2, found, err := h.a.sessionRecord(h.reqCtx(), s2)
	if err != nil || !found || rec2.Cwd != h.cwdOf(s2) {
		t.Fatalf("sessionRecord 应从缓存返回 %s：%+v（found=%v，err=%v）", s2, rec2, found, err)
	}
	if cached, ok := h.a.cachedSession(s2); !ok || cached != rec2 {
		t.Errorf("cachedSession 应返回与 sessionRecord 相同的记录：%+v", cached)
	}
	if n := countList(mark); n != 0 {
		t.Errorf("缓存命中时 sessionRecord 不应发请求，实际读了 %d 次 session/list", n)
	}

	mark = h.mark()
	if _, found, err := h.a.sessionRecord(h.reqCtx(), missing); err != nil || found {
		t.Errorf("不存在的会话应返回 found 为 false、err 为 nil，实际为 %v、%v", found, err)
	}
	if n := countList(mark); n != 1 {
		t.Errorf("不存在的会话应读一次 session/list，实际 %d 次", n)
	}
	mark = h.mark()
	if _, found, err := h.a.sessionRecord(h.reqCtx(), ""); err != nil || found {
		t.Errorf("空的会话 ID 应返回 found 为 false、err 为 nil，实际为 %v、%v", found, err)
	}
	if n := countList(mark); n != 0 {
		t.Errorf("空的会话 ID 不应发请求，实际读了 %d 次 session/list", n)
	}

	newRec := kiro.SessionSummary{SessionID: fresh, Cwd: "/workspace/new-session", Source: "local", Status: "idle"}
	h.a.rememberSession(newRec)
	list, err := h.a.refreshSessionList(h.reqCtx())
	if err != nil {
		t.Fatalf("refreshSessionList 失败：%v", err)
	}
	for _, r := range list {
		if r.SessionID == fresh {
			t.Error("refreshSessionList 应原样返回 Kiro 的列表，不含 rememberSession 的记录")
		}
	}
	mark = h.mark()
	if got, found, err := h.a.sessionRecord(h.reqCtx(), fresh); err != nil || !found || got != newRec {
		t.Errorf("新建、尚未出现在列表中的会话在读取之后仍应可查：%+v（found=%v，err=%v）", got, found, err)
	}
	if n := countList(mark); n != 0 {
		t.Errorf("rememberSession 的记录应命中缓存，实际读了 %d 次 session/list", n)
	}
	renamed := rec
	renamed.Title = "重命名后的标题"
	h.a.rememberSession(renamed)
	if got, _ := h.a.cachedSession(s1); got.Title != renamed.Title {
		t.Errorf("rememberSession 应覆盖已有记录，标题为 %q", got.Title)
	}

	if err := h.client.DeleteSession(h.reqCtx(), s2); err != nil {
		t.Fatalf("在 Fake 中删除会话失败：%v", err)
	}
	if _, err := h.a.refreshSessionList(h.reqCtx()); err != nil {
		t.Fatalf("refreshSessionList 失败：%v", err)
	}
	if _, ok := h.a.cachedSession(s2); ok {
		t.Error("Kiro 中已删除的会话在读取之后应从缓存中消失")
	}
	if got, _ := h.a.cachedSession(s1); got.Title != info.Title {
		t.Errorf("读取之后标题应以 Kiro 的列表为准，实际为 %q", got.Title)
	}

	h.a.forgetSession(s1)
	if _, ok := h.a.cachedSession(s1); ok {
		t.Error("forgetSession 之后 cachedSession 应查不到记录")
	}
	mark = h.mark()
	if _, found, err := h.a.sessionRecord(h.reqCtx(), s1); err != nil || !found {
		t.Errorf("forgetSession 之后 Kiro 中仍有该会话时 sessionRecord 应重新读取并找到它：%v、%v", found, err)
	}
	if n := countList(mark); n != 1 {
		t.Errorf("forgetSession 之后 sessionRecord 应读一次 session/list，实际 %d 次", n)
	}
	if spans := h.log().Spans(""); len(spans) > 0 {
		t.Errorf("缓存函数不应打开任何会话，Fake 记录了 %+v", spans)
	}
}

// 覆盖：需求 9.3（bridgeserver 并发调用适配器方法，见设计 Concurrency Model。并发读取 session/list 与读写缓存
// （refreshSessionList、sessionRecord、cachedSession、rememberSession、forgetSession）不死锁、不出错；全部结束后再读
// 一次列表，缓存与 Kiro 的列表一致，不残留变化）
func TestSessionsCacheConcurrent(t *testing.T) {
	ids := []string{"sess_sessions-conc-1", "sess_sessions-conc-2", "sess_sessions-conc-3"}
	sc := harnessSessionScenario(ids...)
	sc.ListPageSize = 2
	h := harnessNew(t, sc)
	ctx := h.reqCtx()

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 20 {
				id := ids[(g+i)%len(ids)]
				var err error
				switch (g + i) % 4 {
				case 0:
					_, err = h.a.refreshSessionList(ctx)
				case 1:
					_, _, err = h.a.sessionRecord(ctx, id)
				case 2:
					h.a.rememberSession(kiro.SessionSummary{SessionID: id, Cwd: "/workspace/concurrent", Title: "并发写入的标题"})
				case 3:
					h.a.forgetSession(id)
					h.a.cachedSession(id)
				}
				if err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(harnessTimeout):
		t.Fatal("并发读写会话记录缓存没有在期限内结束")
	}
	close(errs)
	for err := range errs {
		t.Errorf("并发读取 session/list 失败：%v", err)
	}

	if _, err := h.a.refreshSessionList(ctx); err != nil {
		t.Fatalf("refreshSessionList 失败：%v", err)
	}
	for i, id := range ids {
		if rec, ok := h.a.cachedSession(id); !ok || rec.Title != fmt.Sprintf("测试会话 %d", i+1) || rec.Cwd != h.cwdOf(id) {
			t.Errorf("最后一次读取之后缓存应与 Kiro 的列表一致：%s 为 %+v（%v）", id, rec, ok)
		}
	}
	if n := sessionsTestEdits(h.a.sessions); n != 0 {
		t.Errorf("最后一次读取之后不应残留变化，仍有 %d 项", n)
	}
}

// 覆盖：需求 8.2、8.3、8.4、8.8（会话到 NativeSessionHint 的字段映射；Active 当且仅当插件有 Active_Turn，或 status 为
// in_progress、waiting_on_user，idle、failed、空串与未知值不算，待处理审批不影响 Active；没有 agentMode 时省略 agent_mode；
// 缺少 source 的会话按本机会话处理，remote 不是本机会话；Metadata 与 session_hint.metadata 由同一个函数
// sessionsHintMetadata 生成，设计决定 D13；nativeSessionOf 的字段）
func TestSessionsHintMapping(t *testing.T) {
	updated := time.Date(2026, 1, 2, 3, 4, 5, 6_000_000, time.UTC)
	rec := kiro.SessionSummary{SessionID: "sess_map-1", Cwd: "/workspace/map", Title: " 标题 ", UpdatedAt: updated,
		AgentMode: "quick-spec", Source: "local", Status: "idle", ExecutionTarget: "local"}
	want := pluginbridge.NativeSessionHint{PluginID: PluginID, NativeSessionID: rec.SessionID, NativeThreadID: rec.SessionID,
		Cwd: rec.Cwd, Title: rec.Title, LastActivityAt: updated, Metadata: map[string]string{"agent_mode": "quick-spec", "source": "local"}}
	if got := sessionsHint(rec, false, false); !reflect.DeepEqual(got, want) {
		t.Errorf("sessionsHint = %+v，应为 %+v", got, want)
	}
	// Metadata 与 session_hint.metadata 由同一个函数生成，运行状态按 sessionsHintStatus 加入（设计决定 D13）。
	for _, c := range []struct{ pluginTurn, pluginApproval bool }{{false, false}, {true, false}, {true, true}, {false, true}} {
		got := sessionsHint(rec, c.pluginTurn, c.pluginApproval).Metadata
		if wantMeta := sessionsHintMetadata(rec, c.pluginTurn, c.pluginApproval); !maps.Equal(got, wantMeta) {
			t.Errorf("插件 Turn 为 %v、待处理审批为 %v 时 Metadata = %v，应为 sessionsHintMetadata 的结果 %v", c.pluginTurn, c.pluginApproval, got, wantMeta)
		}
		if status := sessionsHintStatus(rec.Status, c.pluginTurn, c.pluginApproval); got[sessionsMetaStatus] != status {
			t.Errorf("插件 Turn 为 %v、待处理审批为 %v 时 Metadata.status = %q，应为 %q", c.pluginTurn, c.pluginApproval, got[sessionsMetaStatus], status)
		}
	}

	for _, c := range []struct {
		status     string
		pluginTurn bool
		active     bool
	}{
		{"idle", false, false},
		{"idle", true, true},
		{"in_progress", false, true},
		{"waiting_on_user", false, true},
		{"failed", false, false},
		{"failed", true, true},
		{"", false, false},
		{"paused", false, false},
		{"IN_PROGRESS", false, false},
	} {
		rec.Status = c.status
		if got := sessionsHint(rec, c.pluginTurn, false).Active; got != c.active {
			t.Errorf("status 为 %q、插件 Turn 为 %v 时 Active = %v，应为 %v", c.status, c.pluginTurn, got, c.active)
		}
		if got := sessionsHint(rec, c.pluginTurn, true).Active; got != c.active {
			t.Errorf("status 为 %q、插件 Turn 为 %v 时 Active 不应受待处理审批影响，实际为 %v", c.status, c.pluginTurn, got)
		}
	}

	bare := kiro.SessionSummary{SessionID: "sess_map-2"}
	if got := sessionsHint(bare, false, false).Metadata; !maps.Equal(got, map[string]string{"source": "local"}) {
		t.Errorf("没有 agentMode 与 source 的会话 Metadata = %v，应只有 source=local", got)
	}
	for source, local := range map[string]bool{"local": true, "": true, "remote": false, "cloud": false} {
		if got := sessionsIsLocal(kiro.SessionSummary{Source: source}); got != local {
			t.Errorf("source 为 %q 时 sessionsIsLocal = %v，应为 %v", source, got, local)
		}
	}

	wantNative := pluginbridge.NativeSession{PluginID: PluginID, NativeSessionID: rec.SessionID, NativeThreadID: rec.SessionID, Cwd: rec.Cwd}
	if got := nativeSessionOf(rec); got != wantNative {
		t.Errorf("nativeSessionOf = %+v，应为 %+v", got, wantNative)
	}
}

// 覆盖：需求 8.4、16.3（会话列表与 session_hint 的 Metadata.status 的取值，设计决定 D13：插件有待处理的审批时为
// waiting_approval；否则插件有 Active_Turn，或 status 为 in_progress、waiting_on_user 时为 running（Kiro 的 waiting_on_user
// 可能来自其他 Kiro 客户端，Prism 处理不了那边的等待，不显示为待审批）；其余为空、不设该键。status 按原值比较；取值都是
// Hub 归一后保持不变的写法）
func TestSessionsHintStatus(t *testing.T) {
	for _, c := range []struct {
		status         string
		pluginTurn     bool
		pluginApproval bool
		want           string
	}{
		{"idle", false, false, ""},
		{"idle", true, false, "running"},
		{"idle", true, true, "waiting_approval"},
		{"idle", false, true, "waiting_approval"}, // Turn 刚结束、审批尚未收敛
		{"in_progress", false, false, "running"},
		{"in_progress", true, false, "running"},
		{"in_progress", true, true, "waiting_approval"},
		{"waiting_on_user", false, false, "running"},
		{"waiting_on_user", true, false, "running"},
		{"waiting_on_user", true, true, "waiting_approval"},
		{"waiting_on_user", false, true, "waiting_approval"},
		{"failed", false, false, ""},
		{"failed", true, false, "running"},
		{"", false, false, ""},
		{"paused", false, false, ""},
		{"IN_PROGRESS", false, false, ""},
		{"WAITING_ON_USER", false, false, ""},
	} {
		got := sessionsHintStatus(c.status, c.pluginTurn, c.pluginApproval)
		if got != c.want {
			t.Errorf("status 为 %q、插件 Turn 为 %v、待处理审批为 %v 时取值为 %q，应为 %q", c.status, c.pluginTurn, c.pluginApproval, got, c.want)
		}
		hint := pluginbridge.NativeSessionHint{Metadata: map[string]string{}}
		if got != "" {
			hint.Metadata[sessionsMetaStatus] = got
		}
		if hub, want := sessionsTestHubStatus(hint), cmp.Or(c.want, "idle"); hub != want {
			t.Errorf("取值 %q 经 Hub 归一后为 %s，应为 %s", got, hub, want)
		}
	}
}
