package webui

import "time"

type Clock interface {
	Now() time.Time
	NewTimer(time.Duration) Timer
}

type Timer interface {
	C() <-chan time.Time
	Stop() bool
}

type utcClock struct{}

func (utcClock) Now() time.Time { return time.Now().UTC() }

func (utcClock) NewTimer(delay time.Duration) Timer {
	return clockTimer{Timer: time.NewTimer(delay)}
}

type clockTimer struct{ *time.Timer }

func (t clockTimer) C() <-chan time.Time { return t.Timer.C }
