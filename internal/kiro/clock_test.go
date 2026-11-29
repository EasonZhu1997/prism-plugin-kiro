package kiro

// 本文件测试可注入的时钟（clock.go）：ManualClock 只在 Advance 时前进、按到期先后触发计时器，Stop 与 Reset 的语义与
// time 包一致；SystemClock 与 Sleep 的基本行为。测试辅助以 clockTest 为前缀命名。

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

const clockTestTimeout = 5 * time.Second

// clockTestRecv 在 clockTestTimeout 内从 ch 取一个值。
func clockTestRecv(t *testing.T, ch <-chan time.Time, what string) time.Time {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(clockTestTimeout):
		t.Fatalf("等待%s超时", what)
		return time.Time{}
	}
}

// clockTestEmpty 断言 ch 此刻没有值。
func clockTestEmpty(t *testing.T, ch <-chan time.Time, what string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("%s不应触发，却收到 %v", what, v)
	default:
	}
}

// 覆盖：需求 4.5、4.9、4.12 的计时基础（各项期限经可注入的时钟计时：ManualClock 只在 Advance 时前进，按到期时间的
// 先后触发计时器，通道收到的是触发时的虚拟时间，AfterFunc 的函数随之调用）
func TestManualClockFiresInOrder(t *testing.T) {
	start := time.Date(2026, 3, 1, 8, 0, 0, 0, time.UTC)
	c := NewManualClock(start)
	if !c.Now().Equal(start) {
		t.Fatalf("Now = %v，期望 %v", c.Now(), start)
	}
	late := c.NewTimer(3 * time.Second)
	early := c.NewTimer(time.Second)
	called := make(chan time.Time, 1)
	c.AfterFunc(2*time.Second, func() { called <- c.Now() })
	if got := c.Pending(); !slices.Equal(got, []time.Duration{time.Second, 2 * time.Second, 3 * time.Second}) {
		t.Fatalf("Pending = %v", got)
	}

	c.Advance(1500 * time.Millisecond)
	if v := clockTestRecv(t, early.C(), "1 秒的计时器"); !v.Equal(start.Add(time.Second)) {
		t.Errorf("1 秒的计时器收到 %v，期望触发时的虚拟时间 %v", v, start.Add(time.Second))
	}
	clockTestEmpty(t, late.C(), "3 秒的计时器")
	if !c.Now().Equal(start.Add(1500 * time.Millisecond)) {
		t.Errorf("Advance 之后 Now = %v", c.Now())
	}

	c.Advance(time.Second)
	if v := clockTestRecv(t, called, "AfterFunc 的函数"); !v.After(start.Add(2*time.Second - time.Nanosecond)) {
		t.Errorf("AfterFunc 的函数在 %v 调用，早于到期时间", v)
	}
	clockTestEmpty(t, late.C(), "3 秒的计时器")

	c.Advance(time.Second)
	if v := clockTestRecv(t, late.C(), "3 秒的计时器"); !v.Equal(start.Add(3 * time.Second)) {
		t.Errorf("3 秒的计时器收到 %v", v)
	}
	if got := c.Pending(); len(got) != 0 {
		t.Errorf("全部触发后 Pending = %v", got)
	}
	if NewManualClock(time.Time{}).Now().IsZero() {
		t.Errorf("零值起点应换成固定的起点")
	}
}

// 覆盖：需求 4.5、4.9、4.12 的计时基础（Stop 与 Reset 的返回值与 time 包一致；之后通道不再收到调用之前的过期值；
// 不大于 0 的时长立即触发）
func TestManualClockStopAndReset(t *testing.T) {
	c := NewManualClock(time.Time{})
	tm := c.NewTimer(time.Second)
	if !tm.Stop() {
		t.Errorf("等待中的计时器 Stop 应返回 true")
	}
	if tm.Stop() {
		t.Errorf("已停止的计时器 Stop 应返回 false")
	}
	c.Advance(2 * time.Second)
	clockTestEmpty(t, tm.C(), "已停止的计时器")
	if tm.Reset(time.Second) {
		t.Errorf("已停止的计时器 Reset 应返回 false")
	}
	if !tm.Reset(2 * time.Second) {
		t.Errorf("等待中的计时器 Reset 应返回 true")
	}
	c.Advance(time.Second)
	clockTestEmpty(t, tm.C(), "重新计时的计时器")
	c.Advance(time.Second)
	clockTestRecv(t, tm.C(), "重新计时的计时器")

	// 触发后没有取走的值在 Reset 时丢弃。
	stale := c.NewTimer(time.Second)
	c.Advance(time.Second)
	if stale.Reset(time.Second) {
		t.Errorf("已触发的计时器 Reset 应返回 false")
	}
	clockTestEmpty(t, stale.C(), "Reset 之后的旧值")
	c.Advance(time.Second)
	clockTestRecv(t, stale.C(), "Reset 之后的新值")

	clockTestRecv(t, c.NewTimer(0).C(), "时长为 0 的计时器")
	called := make(chan time.Time, 1)
	c.AfterFunc(-time.Second, func() { called <- time.Time{} })
	clockTestRecv(t, called, "时长为负的 AfterFunc")
	af := c.AfterFunc(time.Second, func() { called <- time.Time{} })
	if af.C() != nil {
		t.Errorf("AfterFunc 的计时器 C() 应为 nil")
	}
	if !af.Stop() {
		t.Errorf("等待中的 AfterFunc Stop 应返回 true")
	}
	c.Advance(time.Second)
	select {
	case <-called:
		t.Errorf("已停止的 AfterFunc 不应调用函数")
	case <-time.After(20 * time.Millisecond):
	}
}

// 覆盖：需求 4.5、4.9、4.12 的计时基础（测试可以先等被测代码开始计时再推进时间：WaitPending 等到计时器建立，
// Pending 报告剩余时长；Sleep 在虚拟时间推进后返回，ctx 结束时提前返回）
func TestManualClockWaitPendingAndSleep(t *testing.T) {
	c := NewManualClock(time.Time{})
	ctx, cancel := context.WithTimeout(context.Background(), clockTestTimeout)
	defer cancel()
	slept := make(chan error, 1)
	go func() { slept <- Sleep(ctx, c, 10*time.Second) }()
	if err := c.WaitPending(ctx, 1); err != nil {
		t.Fatalf("WaitPending：%v", err)
	}
	if got := c.Pending(); !slices.Equal(got, []time.Duration{10 * time.Second}) {
		t.Fatalf("Pending = %v，期望 [10s]", got)
	}
	c.Advance(4 * time.Second)
	if got := c.Pending(); !slices.Equal(got, []time.Duration{6 * time.Second}) {
		t.Errorf("推进 4 秒后 Pending = %v，期望 [6s]", got)
	}
	select {
	case err := <-slept:
		t.Fatalf("推进 4 秒时 Sleep 不应返回：%v", err)
	default:
	}
	c.Advance(6 * time.Second)
	select {
	case err := <-slept:
		if err != nil {
			t.Errorf("Sleep 返回 %v", err)
		}
	case <-time.After(clockTestTimeout):
		t.Fatal("推进 10 秒后 Sleep 没有返回")
	}

	done, cancelDone := context.WithCancel(context.Background())
	cancelDone()
	if err := c.WaitPending(done, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("ctx 已结束时 WaitPending = %v", err)
	}
	if err := Sleep(done, c, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("ctx 已结束时 Sleep = %v", err)
	}
	if err := Sleep(ctx, c, 0); err != nil {
		t.Errorf("时长为 0 时 Sleep = %v", err)
	}
}

// 覆盖：需求 4.5、4.9、4.12 的计时基础（生产代码使用的 SystemClock 与 time 包一致；Clock 为 nil 时 Sleep 用真实时钟）
func TestSystemClock(t *testing.T) {
	c := SystemClock()
	if d := time.Since(c.Now()); d < 0 || d > time.Minute {
		t.Errorf("SystemClock.Now 与 time.Now 相差 %v", d)
	}
	tm := c.NewTimer(time.Millisecond)
	clockTestRecv(t, tm.C(), "真实计时器")
	if tm.Stop() {
		t.Errorf("已触发的真实计时器 Stop 应返回 false")
	}
	called := make(chan time.Time, 1)
	c.AfterFunc(time.Millisecond, func() { called <- time.Now() })
	clockTestRecv(t, called, "真实 AfterFunc")
	if err := Sleep(context.Background(), nil, time.Millisecond); err != nil {
		t.Errorf("Sleep 返回 %v", err)
	}
	if clockOr(nil) == nil {
		t.Errorf("clockOr(nil) 应返回真实时钟")
	}
}
