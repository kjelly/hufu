package team

import (
	"fmt"
	"testing"
)

// Isolate state scans from worker latency. The blocked workload always skips
// the pending head, like a resource conflict that lasts the entire batch.
func scanNext(states []TaskStatus, from int, blocked bool) (int, int) {
	for i := from; i < len(states); i++ {
		if states[i] == TaskPending && !(blocked && i == 0) {
			return i, i - from + 1
		}
	}
	return -1, len(states) - from
}

func scanBatch(s *dagScheduler, blocked bool) int {
	for i := range s.states {
		s.states[i] = TaskPending
	}
	rounds := len(s.states)
	if blocked {
		rounds--
	}
	visits := 0
	for range rounds {
		idx, n := scanNext(s.states, 0, blocked)
		s.states[idx] = TaskInProgress
		visits += n
	}
	return visits
}

func TestDAGScanVisits(t *testing.T) {
	for _, n := range []int{4, 32, 1024, 4096} {
		s := &dagScheduler{states: make([]TaskStatus, n)}
		if got, want := scanBatch(s, false), n*(n+1)/2; got != want {
			t.Fatalf("wide n=%d: %d visits, want %d", n, got, want)
		}
		if got, want := scanBatch(s, true), n*(n+1)/2-1; got != want || s.states[0] != TaskPending {
			t.Fatalf("blocked n=%d: %d visits, want %d and pending head", n, got, want)
		}
	}
}

func BenchmarkDAGScan(b *testing.B) {
	for _, n := range []int{32, 1024, 4096} {
		for _, workload := range []string{"wide", "blocked"} {
			b.Run(fmt.Sprintf("%s/%d/reference", workload, n), func(b *testing.B) {
				s := &dagScheduler{states: make([]TaskStatus, n)}
				b.ReportAllocs()
				var visits int
				for b.Loop() {
					visits = scanBatch(s, workload == "blocked")
				}
				b.ReportMetric(float64(visits), "visits/op")
			})
		}
	}
}
