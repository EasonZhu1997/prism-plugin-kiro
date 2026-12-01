// Feature: prism-plugin-kiro, Property 3: 坏行容错与解析继续
// 覆盖：需求 5.3

package kiro

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"testing/quick"
	"time"
)

const badLinePropMaxLine = 4096

// rpcPropBadLine 生成一行不可解析或应被丢弃的内容（不含换行符）。种类覆盖：截断的 JSON、纯文本、含无效 UTF-8 的随机字节、
// 非对象的 JSON、字段类型错误的对象、既非请求也非响应的对象、没有对应请求的响应，以及超过单行上限的（本身合法的）通知。
func rpcPropBadLine(rng *rand.Rand) []byte {
	switch rng.Intn(9) {
	case 0:
		return []byte(`{"jsonrpc":"2.0","method":"prop/seq","params":{"n":`)
	case 1:
		return []byte(rpcPropString(rng) + " 不是 JSON " + fmt.Sprint(rng.Intn(1000)))
	case 2:
		b := make([]byte, 1+rng.Intn(60))
		for i := range b {
			if b[i] = byte(rng.Intn(256)); b[i] == '\n' {
				b[i] = 0xfe
			}
		}
		return b
	case 3:
		return []byte([]string{`[1,2,3]`, `42`, `"text"`, `true`, `null`}[rng.Intn(5)])
	case 4:
		return []byte(`{"jsonrpc":"2.0","method":5,"params":{}}`)
	case 5:
		return []byte(`{"jsonrpc":"2.0"}`)
	case 6:
		return []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{}}`, 1_000_000+rng.Intn(1000))) // 没有对应请求
	case 7:
		return []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`)
	default:
		pad := strings.Repeat("x", badLinePropMaxLine+1+rng.Intn(3*badLinePropMaxLine))
		return []byte(fmt.Sprintf(`{"jsonrpc":"2.0","method":"prop/seq","params":{"n":-1,"pad":%q}}`, pad))
	}
}

// 对任意由合法行与不可解析行交错构成的 stdout 行序列：所有合法行按到达顺序被处理，全部坏行被丢弃，连接保持打开，
// 挂起的调用仍能在合法响应到达时完成。
func TestPropJSONRPCBadLinesSkipped(t *testing.T) {
	p := rpcTestDial(t, ConnOptions{MaxLineBytes: badLinePropMaxLine})
	seqs := make(chan int, 1024)
	p.conn.HandleNotification("prop/seq", func(n Notification) {
		var params struct {
			N int `json:"n"`
		}
		if json.Unmarshal(n.Params, &params) == nil {
			seqs <- params.N
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	oversize := 0 // 已写入的超限行数，日志中应有同样多条“超过单行上限”的记录
	next := 0     // 跨迭代单调递增的序号，漏处理或乱序都会被发现

	prop := func(seed int64) bool {
		rng := rand.New(rand.NewSource(seed))
		feedBad := func() {
			line := rpcPropBadLine(rng)
			if len(line) > badLinePropMaxLine {
				oversize++
			}
			p.feedRaw(line)
		}

		// 一个挂起的调用横跨整段行序列，它的合法响应夹在中间。
		pc, err := p.conn.Go(ctx, "prop/pending", map[string]any{})
		if err != nil {
			t.Logf("种子 %d：Go 失败：%v", seed, err)
			return false
		}
		f, ok := rpcPropParseFrame(t, p.rpcPropNextLine())
		if !ok {
			return false
		}

		total := 2 + rng.Intn(25)
		replyAt := rng.Intn(total)
		var want []int
		for i := 0; i < total; i++ {
			for j, n := 0, rng.Intn(3); j < n; j++ { // 合法行之间夹 0~2 行坏行
				feedBad()
			}
			if rng.Intn(5) == 0 {
				p.feedRaw([]byte("   ")) // 空白行
			}
			if i == replyAt {
				p.reply(f.ID, map[string]any{"ok": true})
			}
			next++
			want = append(want, next)
			p.feedJSON(map[string]any{"jsonrpc": "2.0", "method": "prop/seq", "params": map[string]any{"n": next, "note": rpcPropString(rng)}})
		}
		feedBad() // 结尾的坏行不应让连接停下，其后再跟一条合法通知作为哨兵
		next++
		want = append(want, next)
		p.feedJSON(map[string]any{"jsonrpc": "2.0", "method": "prop/seq", "params": map[string]any{"n": next}})

		if _, err := pc.Wait(ctx); err != nil {
			t.Logf("种子 %d：挂起的调用没有在坏行之后完成：%v", seed, err)
			return false
		}
		for _, w := range want {
			select {
			case got := <-seqs:
				if got != w {
					t.Logf("种子 %d：期望序号 %d，收到 %d（乱序、漏处理或处理了坏行）", seed, w, got)
					return false
				}
			case <-time.After(rpcTestTimeout):
				t.Logf("种子 %d：序号 %d 没有被处理", seed, w)
				return false
			}
		}
		if err := p.conn.Err(); err != nil {
			t.Logf("种子 %d：坏行不应关闭连接：%v", seed, err)
			return false
		}
		if got := strings.Count(p.logs.String(), string(msgLineTooLong)); got != oversize {
			t.Logf("种子 %d：应记录 %d 条超限行日志，实际 %d 条", seed, oversize, got)
			return false
		}
		// 所有合法行都已处理完：坏行（含超限的合法通知，其序号为 -1）不得产生额外的处理。
		select {
		case extra := <-seqs:
			t.Logf("种子 %d：坏行被当成了合法通知（序号 %d）", seed, extra)
			return false
		default:
		}
		return true
	}
	if err := quick.Check(prop, rpcPropConfig(3)); err != nil {
		t.Fatal(err)
	}
}
