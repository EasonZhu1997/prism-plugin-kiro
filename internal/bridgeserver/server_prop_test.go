// Feature: prism-plugin-kiro, Property 7: waitForRun 不阻塞其他请求（并发）
// 覆盖：需求 6.1、6.2

package bridgeserver

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"sync"
	"testing"
	"testing/quick"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

// 其他请求的候选：每个都是 SDK 的 StdioServer 要等 waitForRun 返回后才会处理的、有响应的 PluginBridge 请求。
func otherRequests(id string) []string {
	session := `"session":` + goldenSessionJSON
	return []string{
		fmt.Sprintf(`{"id":%q,"method":"adapter.probe","params":{}}`, id),
		fmt.Sprintf(`{"id":%q,"method":"adapter.discover","params":{}}`, id),
		fmt.Sprintf(`{"id":%q,"method":"adapter.interrupt","params":{%s,"task_id":"run-x"}}`, id, session),
		fmt.Sprintf(`{"id":%q,"method":"adapter.resolveApproval","params":{%s,"approval_request_id":"appr-1","action_id":"allow_once"}}`, id, session),
		fmt.Sprintf(`{"id":%q,"method":"adapter.readDetail","params":{%s}}`, id, session),
		fmt.Sprintf(`{"id":%q,"method":"adapter.send","params":{%s,"message":{"text":"你好"}}}`, id, session),
		fmt.Sprintf(`{"id":%q,"method":"adapter.verifyVisibility","params":{%s,"marker":"m"}}`, id, session),
		fmt.Sprintf(`{"id":%q,"method":"adapter.controlSession","params":{%s,"action":"rename","name":"x"}}`, id, session),
		fmt.Sprintf(`{"id":%q,"method":"adapter.listSessions","params":{}}`, id),
		fmt.Sprintf(`{"id":%q,"method":"adapter.nosuchmethod","params":{}}`, id), // 未知方法也要立即得到错误响应
	}
}

// sendWithin 写入一行请求；服务端若因 waitForRun 阻塞而停止读取，管道写入会一直阻塞，这里 5 秒后判为失败而不是挂起。
func sendWithin(t *testing.T, h *serverHarness, request string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.WriteString(h.in, request+"\n")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		h.closeInput()
		t.Fatalf("服务端 5 秒内没有读取请求（被阻塞的 waitForRun 拖住了读取循环）：%.80s", request)
	}
}

// 对任意数量的未返回的 waitForRun 与随后到达的任意其他请求序列：其他请求都能得到响应（不必等 waitForRun 返回），
// 释放 waitForRun 之后它们才返回。用管道上的真实服务端，不依赖 sleep。
func TestPropWaitForRunDoesNotBlockOthers(t *testing.T) {
	var mu sync.Mutex
	releases := map[string]chan struct{}{} // run_id → 释放信号
	blocked := make(chan string, 64)       // 已进入阻塞的 run_id
	release := func(runID string) chan struct{} {
		mu.Lock()
		defer mu.Unlock()
		ch, ok := releases[runID]
		if !ok {
			ch = make(chan struct{})
			releases[runID] = ch
		}
		return ch
	}
	adapter := &funcAdapter{
		waitForRun: func(ctx context.Context, _ pluginbridge.NativeSession, runID string) (pluginbridge.PluginEvent, error) {
			ch := release(runID)
			blocked <- runID
			select {
			case <-ch:
				return pluginbridge.PluginEvent{ID: "evt-" + runID, Type: "run.completed", Status: "completed", CreatedAt: goldenTime}, nil
			case <-ctx.Done():
				return pluginbridge.PluginEvent{}, ctx.Err()
			}
		},
		readHistory: func(ctx context.Context, _ pluginbridge.NativeSession, _ pluginbridge.HistoryStreamRequest) (<-chan pluginbridge.HistoryStreamEvent, error) {
			return nil, nil
		},
	}
	h := startServer(t, &Server{Adapter: adapter})

	round := 0
	prop := func(seed int64) bool {
		round++
		rng := rand.New(rand.NewSource(seed))
		session := `"session":` + goldenSessionJSON

		// 1~3 个 waitForRun 先到达并保持阻塞。
		waits := make([]string, 1+rng.Intn(3))
		for i := range waits {
			waits[i] = fmt.Sprintf("run-%d-%d", round, i)
			sendWithin(t, h, fmt.Sprintf(`{"id":"wait-%s","method":"adapter.waitForRun","params":{%s,"run_id":%q}}`, waits[i], session, waits[i]))
		}
		for range waits {
			receive(t, blocked, "WaitForRun 进入阻塞")
		}

		// 随后到达 1~12 个任意其他请求，穿插其间的更多 waitForRun 同样保持阻塞。
		want := map[string]bool{}
		pool := otherRequests("")
		for i, n := 0, 1+rng.Intn(12); i < n; i++ {
			if rng.Intn(6) == 0 {
				extra := fmt.Sprintf("run-%d-x%d", round, i)
				waits = append(waits, extra)
				sendWithin(t, h, fmt.Sprintf(`{"id":"wait-%s","method":"adapter.waitForRun","params":{%s,"run_id":%q}}`, extra, session, extra))
				receive(t, blocked, "WaitForRun 进入阻塞")
				continue
			}
			id := fmt.Sprintf("req-%d-%d", round, i)
			want[id] = true
			sendWithin(t, h, otherRequests(id)[rng.Intn(len(pool))])
		}

		// 所有其他请求都在 waitForRun 仍阻塞时得到响应；其间不应出现 waitForRun 的响应。
		for remaining := len(want); remaining > 0; remaining-- {
			resp := responseOf(t, h.next(t))
			if !want[resp.ID] {
				t.Logf("种子 %d：waitForRun 仍阻塞时收到了意外的响应 %q", seed, resp.ID)
				return false
			}
			delete(want, resp.ID)
		}

		// 释放后每个 waitForRun 恰好返回一次。
		pending := map[string]bool{}
		for _, runID := range waits {
			pending["wait-"+runID] = true
			close(release(runID))
		}
		for range waits {
			resp := responseOf(t, h.next(t))
			if !pending[resp.ID] || !resp.OK {
				t.Logf("种子 %d：释放后收到意外的响应 %+v", seed, resp)
				return false
			}
			delete(pending, resp.ID)
		}
		return true
	}
	cfg := &quick.Config{MaxCount: 100, Rand: rand.New(rand.NewSource(7))}
	start := time.Now()
	if err := quick.Check(prop, cfg); err != nil {
		t.Fatal(err)
	}
	t.Logf("100 轮用时 %v", time.Since(start))
}
