// Feature: prism-plugin-kiro, Property 5: 只调用已公布方法
// 覆盖：需求 5.6

package kiro

import (
	"context"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// 候选的 Kiro 扩展方法；其中 _kiro/other 只用来检验“公布了但插件不会调用”的方法不会被误发。
var methodsPropExtensions = []string{MethodKiroSessionHistory, MethodKiroSessionRename, MethodKiroSessionDelete, MethodSessionSteer, "_kiro/other"}

// methodsPropCase 是随机的能力声明：五项标准能力与 Extension_Method_List 的随机子集。
type methodsPropCase struct {
	LoadSession, Image, List, Delete, Close bool
	Extensions                              []string
	Order                                   []int // 各操作的执行顺序
}

// Generate 实现 quick.Generator。
func (methodsPropCase) Generate(rng *rand.Rand, _ int) reflect.Value {
	return reflect.ValueOf(newMethodsPropCase(rng))
}

func newMethodsPropCase(rng *rand.Rand) methodsPropCase {
	c := methodsPropCase{
		LoadSession: rng.Intn(2) == 0, Image: rng.Intn(2) == 0, List: rng.Intn(2) == 0,
		Delete: rng.Intn(2) == 0, Close: rng.Intn(2) == 0,
		Extensions: []string{}, // 非 nil：空列表表示什么扩展都不公布
		Order:      rng.Perm(methodsPropOps),
	}
	for _, m := range methodsPropExtensions {
		if rng.Intn(2) == 0 {
			c.Extensions = append(c.Extensions, m)
		}
	}
	return c
}

const methodsPropOps = 13

// allowed 是独立于 InitializeResult.Advertises 的预期：标准方法按能力声明，Kiro 扩展按 Extension_Method_List。
func (c methodsPropCase) allowed(method string) bool {
	switch method {
	case MethodInitialize, MethodSessionNew, MethodSessionPrompt, MethodSessionCancel, MethodSessionSetMode, MethodSessionSetConfigOption:
		return true
	case MethodSessionLoad:
		return c.LoadSession
	case MethodSessionList:
		return c.List
	case MethodSessionDelete:
		return c.Delete
	case MethodSessionClose:
		return c.Close
	}
	return strings.HasPrefix(method, "_") && slices.Contains(c.Extensions, method)
}

// 对任意 initialize 能力集合与 Extension_Method_List：调用 Client 的全部方法后，Fake 记录的请求与通知方法
// 都属于“标准能力 ∪ 公布扩展”；含图片的 prompt 只在公布图片能力时发出。
func TestPropClientOnlyCallsAdvertisedMethods(t *testing.T) {
	const sid = "sess_prop-1"
	prop := func(c methodsPropCase) bool {
		r := clientTestNewRig(t, &fakeacp.Scenario{
			Quiet:    true,
			Sessions: []fakeacp.SessionSpec{{SessionID: sid, Cwd: "/workspace/project", Turns: []fakeacp.TurnSpec{clientTestTurn("早先的消息")}}},
			Initialize: fakeacp.InitializeSpec{
				LoadSession: fakeacp.Bool(c.LoadSession), Image: fakeacp.Bool(c.Image), List: fakeacp.Bool(c.List),
				Delete: fakeacp.Bool(c.Delete), Close: fakeacp.Bool(c.Close), ExtensionMethods: c.Extensions,
			},
		})
		if _, err := r.client.EnsureStarted(r.ctx); err != nil {
			t.Logf("EnsureStarted 失败：%v", err)
			return false
		}
		// 会话 ID 由 SessionNew 取得，其余操作作用于它；SessionNew 失败时仍以预置会话调用，只看发出的方法。
		target := sid
		ops := []func(){
			func() { _, _ = r.client.SessionList(r.ctx) },
			func() {
				if cfg, err := r.client.SessionNew(r.ctx, NewSessionParams{Cwd: "/workspace/project"}); err == nil {
					target = cfg.SessionID
				}
			},
			func() {
				_, _ = r.client.SessionLoad(r.ctx, LoadSessionParams{SessionID: sid, Cwd: "/workspace/project"})
			},
			func() { _ = r.client.SessionClose(r.ctx, sid) },
			func() { _ = r.client.SetMode(r.ctx, target, "vibe") },
			func() { _ = r.client.SetConfigOption(r.ctx, target, "model", "auto") },
			func() { _ = r.client.Cancel(r.ctx, target) },
			func() { _ = r.client.RenameSession(r.ctx, sid, "新标题") },
			func() { _ = r.client.DeleteSession(r.ctx, sid) },
			func() { _, _ = r.client.ReadHistory(r.ctx, sid, "msg-1", 10) },
			func() { _ = r.client.Steer(r.ctx, target, "补充说明") },
			func() {
				if h, err := r.client.Prompt(r.ctx, target, []ContentBlock{TextBlock("你好")}); err == nil {
					wctx, cancel := context.WithTimeout(r.ctx, 3*time.Second)
					defer cancel()
					_, _ = h.Wait(wctx)
				}
			},
			func() {
				if h, err := r.client.Prompt(r.ctx, target, []ContentBlock{TextBlock("看图"), ImageBlock("image/png", clientTestPNG)}); err == nil {
					wctx, cancel := context.WithTimeout(r.ctx, 3*time.Second)
					defer cancel()
					_, _ = h.Wait(wctx)
				}
			},
		}
		if len(ops) != methodsPropOps {
			t.Fatalf("操作数 %d 与 methodsPropOps=%d 不一致", len(ops), methodsPropOps)
		}
		for _, i := range c.Order {
			ops[i]()
		}

		log := r.world.Log()
		for _, rec := range append(log.Requests(), log.NotificationsIn("")...) {
			if !c.allowed(rec.Method) {
				t.Logf("能力 %+v：调用了未公布的方法 %s", c, rec.Method)
				return false
			}
		}
		if bad := log.Unadvertised(); len(bad) != 0 {
			t.Logf("能力 %+v：Fake 判定调用了未公布的方法 %+v", c, bad)
			return false
		}
		if !c.Image {
			for _, rec := range log.Calls(MethodSessionPrompt) {
				if strings.Contains(string(rec.Params), `"image"`) {
					t.Logf("未公布图片 prompt 能力，却发出了含图片的 prompt：%s", rec.Params)
					return false
				}
			}
		}
		return true
	}
	cfg := &quick.Config{MaxCount: 100, Rand: rand.New(rand.NewSource(5))}
	if err := quick.Check(prop, cfg); err != nil {
		t.Fatal(err)
	}
}
