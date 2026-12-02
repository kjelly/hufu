package webui

import (
	"sync"
	"time"
)

type testClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  map[*testTimer]struct{}
	created chan *testTimer
}

func newTestClock() *testClock {
	return &testClock{
		now:    time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC),
		timers: make(map[*testTimer]struct{}), created: make(chan *testTimer, 128),
	}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) NewTimer(delay time.Duration) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &testTimer{clock: c, deadline: c.now.Add(delay), tick: make(chan time.Time, 1)}
	c.timers[t] = struct{}{}
	c.fireDue()
	c.created <- t
	return t
}

func (c *testClock) advance(delta time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(delta)
	c.fireDue()
}

func (c *testClock) fireDue() {
	for timer := range c.timers {
		if !timer.deadline.After(c.now) {
			delete(c.timers, timer)
			timer.tick <- c.now
		}
	}
}

type testTimer struct {
	clock    *testClock
	deadline time.Time
	tick     chan time.Time
}

func (t *testTimer) C() <-chan time.Time { return t.tick }

func (t *testTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	_, active := t.clock.timers[t]
	delete(t.clock.timers, t)
	return active
}
