package adapter

// Feature: prism-plugin-kiro, Property 24: verifyVisibility 标记语义
// 覆盖：需求 10.11
//
// 随机生成会话消息（每个 Turn 有用户消息、思考与助手回复，文本取自小字符集，使标记常常恰好出现在某处）与标记文本（取自用户消息、
// 助手回复、思考的子串，或横跨两条用户消息的边界，或随机文本），按模型判断：Visible 为 true 当且仅当某一条用户消息包含该标记。
// 两层验证：
//   - 纯函数 sendFindMarker：同一条用户消息被拆成多个片段（或是插件刚发出的 prompt 内容块）时拼接之后再比较；
//   - 端到端 VerifyVisibility：Fake 中预置这些 Turn（最多 30 个，超过回放窗口时要向前翻页），会话未打开时加载并读取，
//     读完之后会话已关闭。

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// propBVisTurn 是一个 Turn：用户消息（可拆成多个片段，或是插件发出的 prompt）、思考与助手回复。
type propBVisTurn struct {
	UserChunks []string
	AsPrompt   bool
	Thought    string
	Reply      string
}

func (t propBVisTurn) user() string { return strings.Join(t.UserChunks, "") }

type propBVisCase struct {
	Turns  []propBVisTurn
	Marker string
}

// propBVisText 返回不以空白开头或结尾的随机文本（Kiro 的回放不保证保留首尾空白）。
func propBVisText(r *rand.Rand, minLen, maxLen int) string {
	s := strings.TrimSpace(propBText(r, []rune("abc甲乙丙 "), minLen, maxLen))
	if s == "" {
		return "a"
	}
	return s
}

func propBGenVisibility(maxTurns int) func(r *rand.Rand) propBVisCase {
	return func(r *rand.Rand) propBVisCase {
		c := propBVisCase{}
		for i, n := 0, r.Intn(maxTurns+1); i < n; i++ {
			turn := propBVisTurn{Thought: propBVisText(r, 1, 10), Reply: propBVisText(r, 1, 10), AsPrompt: r.Intn(4) == 0}
			user := propBVisText(r, 1, 12)
			runes := []rune(user)
			for len(runes) > 1 && r.Intn(3) == 0 { // 随机拆成多个片段
				cut := 1 + r.Intn(len(runes)-1)
				turn.UserChunks = append(turn.UserChunks, string(runes[:cut]))
				runes = runes[cut:]
			}
			turn.UserChunks = append(turn.UserChunks, string(runes))
			c.Turns = append(c.Turns, turn)
		}
		c.Marker = propBGenMarker(r, c.Turns)
		return c
	}
}

// propBGenMarker 返回非空白的标记：取自某条用户消息、助手回复或思考的子串，横跨两条用户消息的边界，或随机文本。
func propBGenMarker(r *rand.Rand, turns []propBVisTurn) string {
	sub := func(s string) string {
		runes := []rune(s)
		i := r.Intn(len(runes))
		j := i + 1 + r.Intn(min(5, len(runes)-i))
		return string(runes[i:j])
	}
	var marker string
	if len(turns) == 0 {
		marker = propBVisText(r, 1, 4)
	} else {
		turn := turns[r.Intn(len(turns))]
		switch r.Intn(5) {
		case 0, 1:
			marker = sub(turn.user())
		case 2:
			marker = sub(turn.Reply)
		case 3:
			marker = sub(turn.Thought)
		default:
			if len(turns) > 1 {
				k := r.Intn(len(turns) - 1)
				a, b := []rune(turns[k].user()), []rune(turns[k+1].user())
				marker = string(a[len(a)-1-r.Intn(min(3, len(a))):]) + string(b[:1+r.Intn(min(3, len(b)))])
			} else {
				marker = propBVisText(r, 1, 6)
			}
		}
	}
	if strings.TrimSpace(marker) == "" {
		marker = propBVisText(r, 1, 6)
	}
	return marker
}

// propBVisWant 是模型：某一条用户消息包含标记。
func propBVisWant(c propBVisCase) bool {
	for _, t := range c.Turns {
		if strings.Contains(t.user(), c.Marker) {
			return true
		}
	}
	return false
}

// propBVisEntries 把 Turn 展开为正文条目：用户消息的片段、思考与助手回复；AsPrompt 的用户消息是插件发出的 prompt 内容块。
func propBVisEntries(turns []propBVisTurn) []kiro.TranscriptEntry {
	chunk := func(kind, id, text string) kiro.TranscriptEntry {
		block := kiro.TextBlock(text)
		u := kiro.SessionUpdate{SessionUpdate: kind, Content: &block}
		u.Meta.Kiro.MessageID = id
		return kiro.TranscriptEntry{Update: u}
	}
	var entries []kiro.TranscriptEntry
	for i, t := range turns {
		for _, text := range t.UserChunks {
			e := chunk(kiro.UpdateUserMessageChunk, fmt.Sprintf("u-%d", i), text)
			if t.AsPrompt {
				e.Prompt, e.RunID, e.Update.Meta.Kiro.MessageID = true, fmt.Sprintf("run-%d", i), ""
			}
			entries = append(entries, e)
		}
		entries = append(entries,
			chunk(kiro.UpdateAgentThoughtChunk, fmt.Sprintf("t-%d", i), t.Thought),
			chunk(kiro.UpdateAgentMessageChunk, fmt.Sprintf("a-%d", i), t.Reply))
	}
	return entries
}

func TestPropertyBFindMarkerMatchesUserMessagesOnly(t *testing.T) {
	propBCheck(t, 2401, propBGenVisibility(8), func(t *testing.T, c propBVisCase) error {
		_, got := sendFindMarker(propBVisEntries(c.Turns), c.Marker)
		if want := propBVisWant(c); got != want {
			return fmt.Errorf("标记 %q：sendFindMarker 应为 %v，实际为 %v", c.Marker, want, got)
		}
		return nil
	})
}

func TestPropertyBVerifyVisibilityMarkerSemantics(t *testing.T) {
	propBCheck(t, 2402, propBGenVisibility(30), func(t *testing.T, c propBVisCase) error {
		const id = "sess_pb24"
		sc := harnessSessionScenario(id)
		for _, turn := range c.Turns {
			sc.Sessions[0].Turns = append(sc.Sessions[0].Turns, fakeacp.TurnSpec{
				User: &fakeacp.UserSpec{Text: turn.user()},
				Steps: []fakeacp.Step{
					{Type: fakeacp.StepThought, Text: turn.Thought},
					{Type: fakeacp.StepMessage, Text: turn.Reply},
				},
			})
		}
		h := harnessNew(t, sc)
		res, err := h.a.VerifyVisibility(h.reqCtx(), h.native(id), c.Marker)
		if err != nil {
			return fmt.Errorf("verifyVisibility 应成功，实际为 %v", err)
		}
		if want := propBVisWant(c); res.Visible != want {
			return fmt.Errorf("标记 %q（%d 个 Turn）：Visible 应为 %v，实际为 %+v", c.Marker, len(c.Turns), want, res)
		}
		if res.Visible && res.Evidence == "" {
			return fmt.Errorf("Visible 为 true 时应给出 Evidence：%+v", res)
		}
		if !res.Visible && res.FailureReason == "" {
			return fmt.Errorf("Visible 为 false 时应说明原因：%+v", res)
		}
		if h.sm.IsOpen(id) {
			return fmt.Errorf("读完之后会话应已关闭")
		}
		h.waitReleased(id)
		return nil
	})
}
