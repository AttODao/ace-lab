package config

import (
	"sync"
	"time"
)

// Clock abstracts time sources so polling loops, watchdogs, leases, and GC can be tested deterministically.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
	NewTicker(d time.Duration) Ticker
}

// Ticker abstracts time.Ticker.
type Ticker interface {
	C() <-chan time.Time
	Stop()
}

// RealClock delegates to the standard library monotonic wall clock.
type RealClock struct{}

func (RealClock) Now() time.Time                         { return time.Now() }
func (RealClock) After(d time.Duration) <-chan time.Time { return time.After(d) }
func (RealClock) NewTicker(d time.Duration) Ticker       { return realTicker{t: time.NewTicker(d)} }

type realTicker struct{ t *time.Ticker }

func (rt realTicker) C() <-chan time.Time { return rt.t.C }
func (rt realTicker) Stop()               { rt.t.Stop() }

type fakeTimer struct {
	deadline time.Time
	ch       chan time.Time
}

type fakeTicker struct {
	parent  *FakeClock
	step    time.Duration
	next    time.Time
	ch      chan time.Time
	stopped bool
}

func (ft *fakeTicker) C() <-chan time.Time { return ft.ch }

func (ft *fakeTicker) Stop() {
	ft.parent.mu.Lock()
	defer ft.parent.mu.Unlock()
	ft.stopped = true
}

// FakeClock is a thread-safe deterministic Clock for unit and integration tests.
type FakeClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []*fakeTimer
	tickers []*fakeTicker
}

// NewFakeClock creates a FakeClock initialized at start.
func NewFakeClock(start time.Time) *FakeClock {
	return &FakeClock{now: start}
}

// Now returns the current fake time.
func (fc *FakeClock) Now() time.Time {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.now
}

// After returns a channel that receives the fake time once Now reaches Now()+d.
func (fc *FakeClock) After(d time.Duration) <-chan time.Time {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- fc.now
		return ch
	}
	fc.timers = append(fc.timers, &fakeTimer{
		deadline: fc.now.Add(d),
		ch:       ch,
	})
	return ch
}

// NewTicker creates a fake ticker that fires whenever Advance crosses its interval.
func (fc *FakeClock) NewTicker(d time.Duration) Ticker {
	if d <= 0 {
		panic("config: non-positive interval for FakeClock.NewTicker")
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	ft := &fakeTicker{
		parent: fc,
		step:   d,
		next:   fc.now.Add(d),
		ch:     make(chan time.Time, 1),
	}
	fc.tickers = append(fc.tickers, ft)
	return ft
}

// Advance moves the fake clock forward by d and fires all due timers and tickers.
func (fc *FakeClock) Advance(d time.Duration) {
	fc.mu.Lock()
	if d < 0 {
		fc.mu.Unlock()
		return
	}
	fc.now = fc.now.Add(d)
	now := fc.now

	var remainingTimers []*fakeTimer
	var fireTimers []*fakeTimer
	for _, t := range fc.timers {
		if !t.deadline.After(now) {
			fireTimers = append(fireTimers, t)
		} else {
			remainingTimers = append(remainingTimers, t)
		}
	}
	fc.timers = remainingTimers

	var remainingTickers []*fakeTicker
	var fireTickers []*fakeTicker
	for _, tk := range fc.tickers {
		if tk.stopped {
			continue
		}
		remainingTickers = append(remainingTickers, tk)
		if !tk.next.After(now) {
			for !tk.next.After(now) {
				tk.next = tk.next.Add(tk.step)
			}
			fireTickers = append(fireTickers, tk)
		}
	}
	fc.tickers = remainingTickers
	fc.mu.Unlock()

	for _, t := range fireTimers {
		select {
		case t.ch <- now:
		default:
		}
	}
	for _, tk := range fireTickers {
		select {
		case tk.ch <- now:
		default:
		}
	}
}
