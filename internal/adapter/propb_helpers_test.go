package adapter

// 本文件是 B 组属性测试（任务 18.2、19.3、19.4、20.3–20.7）共用的辅助：以 testing/quick 驱动属性，每次迭代在独立的
// 子测试中运行（装置随子测试结束而清理），生成器用固定种子，失败时输出种子与反例，结果可复现。辅助一律以 propB 开头。

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"testing/quick"
)

// propBMaxCount 是每个属性测试的迭代次数（不少于 100）。
const propBMaxCount = 100

// propBCheck 用 quick.Check 驱动属性：gen 由固定种子的随机源生成一个用例，prop 在独立的子测试中检查它，返回非 nil 的错误
// 或在子测试中失败都表示属性不成立。
func propBCheck[C any](t *testing.T, seed int64, gen func(r *rand.Rand) C, prop func(t *testing.T, c C) error) {
	t.Helper()
	iter := 0
	cfg := &quick.Config{
		MaxCount: propBMaxCount,
		Rand:     rand.New(rand.NewSource(seed)),
		Values:   func(args []reflect.Value, r *rand.Rand) { args[0] = reflect.ValueOf(gen(r)) },
	}
	fn := func(c C) bool {
		iter++
		return t.Run(fmt.Sprintf("迭代%03d", iter), func(t *testing.T) {
			if err := prop(t, c); err != nil {
				t.Error(err)
			}
		})
	}
	if err := quick.Check(fn, cfg); err != nil {
		t.Fatalf("属性不成立（种子 %d）：%v", seed, err)
	}
}

// propBPick 从 items 中随机取一项。
func propBPick[T any](r *rand.Rand, items []T) T { return items[r.Intn(len(items))] }

// propBText 返回由 alphabet 中的字符随机组成、长度在 [minLen, maxLen] 的文本。
func propBText(r *rand.Rand, alphabet []rune, minLen, maxLen int) string {
	n := minLen + r.Intn(maxLen-minLen+1)
	out := make([]rune, n)
	for i := range out {
		out[i] = alphabet[r.Intn(len(alphabet))]
	}
	return string(out)
}
