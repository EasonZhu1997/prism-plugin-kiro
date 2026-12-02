package adapter

// 本文件是 C 组属性测试（终态、中断、审批与草稿；设计 Property 10、11、25–30）共用的辅助：确定性的迭代驱动与随机生成器。
// 属性测试用标准库 testing/quick 驱动：quick 的随机源固定，每次迭代拿到一个 int64 种子，种子再生成这一轮的全部输入，
// 因此任何一轮失败都能用子测试名中的种子复现。每一轮在自己的子测试里构造独立的装置（进程内的 Fake_ACP_Agent），装置的
// 清理随子测试结束，不会在 100 轮之间累积。本文件的辅助一律以 propC 开头，避免与其他属性测试组重名。

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"testing"
	"testing/quick"
	"unicode"
	"unicode/utf8"
)

// propCCount 是每条属性的迭代次数（任务要求不少于 100）。
const propCCount = 100

// propCCheck 以固定的随机源运行 propCCount 轮：每轮在子测试 “seed=<种子>” 中调用 fn，fn 内的失败（t.Fatalf 等）使该轮不成立。
// base 区分各属性的随机序列。
func propCCheck(t *testing.T, base int64, fn func(t *testing.T, r *rand.Rand)) {
	t.Helper()
	cfg := &quick.Config{MaxCount: propCCount, Rand: rand.New(rand.NewSource(base))}
	property := func(seed int64) bool {
		return t.Run(fmt.Sprintf("seed=%d", seed), func(st *testing.T) {
			fn(st, rand.New(rand.NewSource(seed)))
		})
	}
	if err := quick.Check(property, cfg); err != nil {
		t.Fatalf("属性不成立：%v", err)
	}
}

// propCAlphabet 是随机文本的字符表：ASCII 字母数字、常见标点、引号与反斜杠（检验 JSON 转义）、中文与增补平面的字符。
var propCAlphabet = []rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 -_./:\"'\\中文测试字符审批草稿终态é😀")

// propCText 返回长度（字符数）在 [minLen, maxLen] 内的随机文本，首尾都不是空白（TrimSpace 之后不变），minLen 至少为 1。
func propCText(r *rand.Rand, minLen, maxLen int) string {
	if minLen < 1 {
		minLen = 1
	}
	n := minLen
	if maxLen > minLen {
		n += r.Intn(maxLen - minLen + 1)
	}
	out := make([]rune, n)
	for i := range out {
		out[i] = propCAlphabet[r.Intn(len(propCAlphabet))]
	}
	for _, edge := range []int{0, n - 1} {
		if unicode.IsSpace(out[edge]) {
			out[edge] = 'x'
		}
	}
	return string(out)
}

// propCPrefixRunes 返回 s 的前 n 个字符（rune）。
func propCPrefixRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// propCHasHan 报告 s 是否含汉字：插件给用户看的说明都是中文。
func propCHasHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// propCPick 返回 list 中随机的一项。
func propCPick[T any](r *rand.Rand, list []T) T { return list[r.Intn(len(list))] }

// propCJSON 把 v 编码为 json.RawMessage；失败时测试失败。
func propCJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("编码 JSON 失败：%v", err)
	}
	return raw
}

// propCOneOf 报告 s 是否等于 list 中的某一项。
func propCOneOf(s string, list ...string) bool {
	for _, item := range list {
		if s == item {
			return true
		}
	}
	return false
}
