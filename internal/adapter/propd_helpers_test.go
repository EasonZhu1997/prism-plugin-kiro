package adapter

// 本文件是 D 组属性测试（任务 25.2–25.7、27.2–27.4）共用的辅助：确定性的随机生成器与 quick.Check 封装。
// 辅助函数一律以 propD 开头，避免与其他组的属性测试重名。
//
// 约定：每个属性测试用 quick.Check 在固定的随机源上生成种子（MaxCount 不少于 100），再由种子派生全部输入，
// 因此失败时报告的种子可以直接复现。

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"testing/quick"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// propDCheck 以 count 个种子运行属性 prop：返回 error 表示属性不成立，测试以该种子报告失败。baseSeed 固定 quick 的随机源，
// 同一份代码每次生成相同的种子序列。
func propDCheck(t *testing.T, count int, baseSeed int64, prop func(seed int64) error) {
	t.Helper()
	var last error
	var lastSeed int64
	cfg := &quick.Config{MaxCount: count, Rand: rand.New(rand.NewSource(baseSeed))}
	err := quick.Check(func(seed int64) bool {
		lastSeed = seed
		last = prop(seed)
		return last == nil
	}, cfg)
	if err != nil {
		t.Fatalf("属性不成立（种子 %d）：%v", lastSeed, last)
	}
}

// propDRand 返回由种子派生的随机源。
func propDRand(seed int64) *rand.Rand { return rand.New(rand.NewSource(seed)) }

// propDPick 在 [lo, hi] 中取一个整数，以较高的概率取到两端与常见的边界值 extra。
func propDPick(r *rand.Rand, lo, hi int, extra ...int) int {
	if r.Intn(4) == 0 {
		cands := append([]int{lo, hi}, extra...)
		v := cands[r.Intn(len(cands))]
		if v >= lo && v <= hi {
			return v
		}
	}
	return lo + r.Intn(hi-lo+1)
}

// propDTurnSpecs 生成 m 个历史 Turn（从旧到新）：用户消息“<tag> 第 i 轮”，随机的思考、工具、回复与引导消息（steer 为
// 引导消息出现的概率，每条引导消息随机成为回放与翻页的窗口起点）。每个 Turn 至少有一段回复，回复为“<tag>-回复-i”。
func propDTurnSpecs(r *rand.Rand, tag string, m int, steer float64) []fakeacp.TurnSpec {
	turns := make([]fakeacp.TurnSpec, 0, m)
	for i := 1; i <= m; i++ {
		var steps []fakeacp.Step
		for j, n := 0, r.Intn(4); j < n; j++ {
			switch r.Intn(3) {
			case 0:
				steps = append(steps, fakeacp.Step{Type: fakeacp.StepThought, Text: fmt.Sprintf("%s-思考-%d-%d", tag, i, j)})
			case 1:
				steps = append(steps, fakeacp.Step{Type: fakeacp.StepTool, Title: fmt.Sprintf("%s-工具-%d-%d", tag, i, j),
					Command: "echo", Output: fmt.Sprintf("out-%d-%d", i, j)})
			default:
				steps = append(steps, fakeacp.Step{Type: fakeacp.StepMessage, Text: fmt.Sprintf("%s-片段-%d-%d", tag, i, j)})
			}
			if r.Float64() < steer {
				steps = append(steps, fakeacp.Step{Type: fakeacp.StepSteer, Text: fmt.Sprintf("%s-追加-%d-%d", tag, i, j),
					WindowEdge: r.Intn(2) == 0})
			}
		}
		steps = append(steps, fakeacp.Step{Type: fakeacp.StepMessage, Text: fmt.Sprintf("%s-回复-%d", tag, i)})
		turns = append(turns, fakeacp.TurnSpec{User: &fakeacp.UserSpec{Text: fmt.Sprintf("%s 第 %d 轮", tag, i)}, Steps: steps})
	}
	return turns
}

// propDUserRound 返回 turn 事件用户消息中“第 N 轮”的 N；不是 propDTurnSpecs 生成的用户消息时返回 0。
func propDUserRound(turn pluginbridge.HistoryTurn) int {
	if len(turn.Messages) == 0 {
		return 0
	}
	text := turn.Messages[0].Content
	i := strings.Index(text, "第 ")
	if i < 0 {
		return 0
	}
	var n int
	if _, err := fmt.Sscanf(text[i:], "第 %d 轮", &n); err != nil {
		return 0
	}
	return n
}

// propDInitialTurns 把初始读取的事件拆成 turn 事件与收尾事件：turn 事件之后必须只有 tail 中给出的类型（按顺序）。
func propDInitialTurns(events []pluginbridge.HistoryStreamEvent, tail ...string) ([]pluginbridge.HistoryStreamEvent, error) {
	n := len(events) - len(tail)
	if n < 0 {
		return nil, fmt.Errorf("事件太少：%s", historyTestDescribe(events))
	}
	for i, typ := range tail {
		if events[n+i].Type != typ {
			return nil, fmt.Errorf("收尾事件应为 %v：%s", tail, historyTestDescribe(events))
		}
	}
	for _, ev := range events[:n] {
		if ev.Type != historyEventTurn || ev.Turn == nil {
			return nil, fmt.Errorf("收尾事件之前只应有 turn 事件：%s", historyTestDescribe(events))
		}
	}
	return events[:n], nil
}

// propDAwaitLive 在注入的时钟（h.manual，须用 harnessManualClock）上等待 Live 历史流 hs 收到满足 match 的事件：每轮先检查已
// 收到的事件，没有时若时钟上有不晚于 historyLiveSettle 的计时器（实时推送的间隔或等待 turn_start 的计时），就把时钟推进到它
// 到期，之后至多再等 2 毫秒的真实时间看有没有新事件。没有真实的 sleep 决定结果：推送只取决于钩子、快照与注入的时钟。
func propDAwaitLive(h *harness, hs *harnessCollector[pluginbridge.HistoryStreamEvent], what string, match func(pluginbridge.HistoryStreamEvent) bool) pluginbridge.HistoryStreamEvent {
	h.t.Helper()
	deadline := time.After(harnessTimeout)
	for {
		hs.mu.Lock()
		for _, it := range hs.items {
			if match(it) {
				hs.mu.Unlock()
				return it
			}
		}
		closed, changed, n := hs.closed, hs.changed, len(hs.items)
		hs.mu.Unlock()
		if closed {
			h.t.Fatalf("等待%s时 channel 已关闭（共收到 %d 项）", what, n)
		}
		if p := h.manual.Pending(); len(p) > 0 && p[0] <= historyLiveSettle {
			h.manual.Advance(p[0])
		}
		select {
		case <-changed:
		case <-time.After(2 * time.Millisecond):
		case <-deadline:
			h.t.Fatalf("等待%s超时（已收到 %d 项）", what, n)
		}
	}
}
