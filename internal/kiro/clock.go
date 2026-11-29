package kiro

// 本文件定义可注入的时钟（任务 14.1 首先需要，SessionManager 与适配器复用）。插件中 1 秒到 30 分钟的各类
// 时限都经 Clock 计时，例如 Supervisor 的 30 秒初始化期限、1 到 30 秒的启动退避与 5 秒的关闭期限。生产代码
// 用 SystemClock；测试注入 ManualClock，按需推进虚拟时间，不做真实等待。

import (
	"context"
	"slices"
	"sync"
	"time"
)

// Clock 是可注入的时钟，并发安全。各方法的语义与 time 包的同名函数相同。
type Clock interface {
	// Now 返回当前时间。
	Now() time.Time
	// NewTimer 返回在 d 之后向 C() 发送当时时间的计时器；d 不大于 0 时立即触发。
	NewTimer(d time.Duration) Timer
	// AfterFunc 在 d 之后于新的 goroutine 中调用 f，返回的计时器可以取消它（其 C() 为 nil）。
	AfterFunc(d time.Duration, f func()) Timer
}

// Timer 是 Clock 创建的计时器，语义与 *time.Timer 相同（Go 1.23 起的语义：Stop 或 Reset 返回之后，C() 不会
// 再收到调用之前的过期值）。
type Timer interface {
	// C 返回触发时接收时间的通道；AfterFunc 创建的计时器返回 nil。
	C() <-chan time.Time
	// Stop 停止计时器；计时器已经触发或已经停止时返回 false。
	Stop() bool
	// Reset 让计时器在 d 之后重新触发，返回调用之前计时器是否仍在等待触发。
	Reset(d time.Duration) bool
}

// SystemClock 返回基于 time 包的真实时钟。
func SystemClock() Clock { return systemClock{} }

// clockOr 返回 c；c 为 nil 时返回 SystemClock()。
func clockOr(c Clock) Clock {
	if c == nil {
		return SystemClock()
	}
	return c
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) NewTimer(d time.Duration) Timer { return systemTimer{time.NewTimer(d)} }

func (systemClock) AfterFunc(d time.Duration, f func()) Timer {
	return systemTimer{time.AfterFunc(d, f)}
}

type systemTimer struct{ t *time.Timer }

func (t systemTimer) C() <-chan time.Time        { return t.t.C }
func (t systemTimer) Stop() bool                 { return t.t.Stop() }
func (t systemTimer) Reset(d time.Duration) bool { return t.t.Reset(d) }

// Sleep 在时钟 c 上等待 d（c 为 nil 时用真实时钟）；ctx 先结束时提前返回 ctx.Err()。d 不大于 0 时只检查 ctx。
func Sleep(ctx context.Context, c Clock, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	t := clockOr(c).NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// manualClockEpoch 是 NewManualClock 在 start 为零值时使用的起点。
var manualClockEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// ManualClock 是只在调用 Advance 时前进的时钟，供测试推进虚拟时间（本包与适配器的测试共用）。
//
// Advance 按到期时间的先后触发期间到期的计时器：NewTimer 的计时器向容量为 1 的通道发送触发时的虚拟时间，
// AfterFunc 的函数在新的 goroutine 中调用（因此它在本次 Advance 中新建的计时器不会在本次触发）。被测代码
// 通常在另一个 goroutine 中开始计时，测试应先用 WaitPending 或 Pending 确认计时器已经建立，再推进时间。
// 并发安全。
type ManualClock struct {
	mu      sync.Mutex
	now     time.Time
	seq     uint64
	pending map[*manualTimer]struct{}
	changed chan struct{} // 待触发的计时器集合或当前时间变化时关闭并换新
}

// NewManualClock 返回从 start 开始的 ManualClock；start 为零值时从 2026-01-01T00:00:00Z 开始。
func NewManualClock(start time.Time) *ManualClock {
	if start.IsZero() {
		start = manualClockEpoch
	}
	return &ManualClock{now: start, pending: map[*manualTimer]struct{}{}, changed: make(chan struct{})}
}

// Now 返回当前的虚拟时间。
func (c *ManualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// NewTimer 返回在虚拟时间推进 d 之后触发的计时器；d 不大于 0 时立即触发。
func (c *ManualClock) NewTimer(d time.Duration) Timer {
	t := &manualTimer{c: c, ch: make(chan time.Time, 1)}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armLocked(t, d)
	return t
}

// AfterFunc 在虚拟时间推进 d 之后于新的 goroutine 中调用 f；d 不大于 0 时立即调用。
func (c *ManualClock) AfterFunc(d time.Duration, f func()) Timer {
	t := &manualTimer{c: c, fn: f}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armLocked(t, d)
	return t
}

// Advance 把虚拟时间推进 d，并按到期时间的先后触发期间到期的计时器（到期时间相同的按建立的先后）。
// d 不大于 0 时时间不变，只触发已经到期的计时器。
func (c *ManualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	target := c.now
	if d > 0 {
		target = c.now.Add(d)
	}
	for {
		next := c.earliestLocked()
		if next == nil || next.when.After(target) {
			break
		}
		if next.when.After(c.now) {
			c.now = next.when
		}
		c.fireLocked(next)
	}
	c.now = target
	c.notifyLocked()
}

// Pending 返回尚未触发的计时器距到期的剩余时长，从小到大排列。
func (c *ManualClock) Pending() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]time.Duration, 0, len(c.pending))
	for t := range c.pending {
		out = append(out, t.when.Sub(c.now))
	}
	slices.Sort(out)
	return out
}

// WaitPending 等待至少 n 个计时器处于待触发状态；ctx 先结束时返回 ctx.Err()。
func (c *ManualClock) WaitPending(ctx context.Context, n int) error {
	for {
		c.mu.Lock()
		if len(c.pending) >= n {
			c.mu.Unlock()
			return nil
		}
		ch := c.changed
		c.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// armLocked 让 t 在 d 之后触发；d 不大于 0 时立即触发。
func (c *ManualClock) armLocked(t *manualTimer, d time.Duration) {
	if d <= 0 {
		c.fireLocked(t)
		return
	}
	c.seq++
	t.when, t.seq = c.now.Add(d), c.seq
	c.pending[t] = struct{}{}
	c.notifyLocked()
}

// fireLocked 把 t 移出待触发集合并触发它。
func (c *ManualClock) fireLocked(t *manualTimer) {
	c.disarmLocked(t)
	if t.ch != nil {
		select {
		case t.ch <- c.now:
		default:
		}
		return
	}
	go t.fn()
}

// disarmLocked 把 t 移出待触发集合，返回它之前是否在其中。
func (c *ManualClock) disarmLocked(t *manualTimer) bool {
	if _, ok := c.pending[t]; !ok {
		return false
	}
	delete(c.pending, t)
	c.notifyLocked()
	return true
}

// earliestLocked 返回最早到期的计时器，没有时返回 nil。
func (c *ManualClock) earliestLocked() *manualTimer {
	var best *manualTimer
	for t := range c.pending {
		if best == nil || t.when.Before(best.when) || (t.when.Equal(best.when) && t.seq < best.seq) {
			best = t
		}
	}
	return best
}

func (c *ManualClock) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// manualTimer 是 ManualClock 的计时器：ch 非 nil 时为 NewTimer 的计时器，否则触发时调用 fn。
type manualTimer struct {
	c    *ManualClock
	ch   chan time.Time
	fn   func()
	when time.Time // 由 c.mu 保护
	seq  uint64    // 由 c.mu 保护
}

func (t *manualTimer) C() <-chan time.Time {
	if t.ch == nil {
		return nil
	}
	return t.ch
}

func (t *manualTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.c.disarmLocked(t)
	t.drainLocked()
	return was
}

func (t *manualTimer) Reset(d time.Duration) bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.c.disarmLocked(t)
	t.drainLocked()
	t.c.armLocked(t, d)
	return was
}

// drainLocked 丢弃通道中尚未取走的过期值。
func (t *manualTimer) drainLocked() {
	if t.ch == nil {
		return
	}
	select {
	case <-t.ch:
	default:
	}
}
