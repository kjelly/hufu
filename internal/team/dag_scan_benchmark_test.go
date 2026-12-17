package team

import (
	"fmt"
	"slices"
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

func scanBatch(s *dagScheduler, blocked, prefix bool, order []int) int {
	s.pendingFrom = 0
	for i := range s.states {
		s.states[i] = TaskPending
	}
	rounds := len(s.states)
	if blocked {
		rounds--
	}
	visits := 0
	for step := range rounds {
		// In these two workloads every skipped index is either absent
		// (wide) or behind the pinned head (blocked). Only admission can
		// advance the lower bound. The reference always starts at zero.
		idx, n := scanNext(s.states, s.pendingFrom, blocked)
		s.states[idx] = TaskInProgress
		if prefix {
			s.advancePendingFrom(idx)
		}
		if order != nil {
			order[step] = idx
		}
		visits += n
	}
	return visits
}

func TestDAGScanVisits(t *testing.T) {
	for _, n := range []int{4, 32, 1024, 4096} {
		for _, blocked := range []bool{false, true} {
			ref := &dagScheduler{states: make([]TaskStatus, n)}
			opt := &dagScheduler{states: make([]TaskStatus, n)}
			want, limit := n*(n+1)/2, 2*n
			if blocked {
				want--
				limit = want + n
			}
			before, after := make([]int, n), make([]int, n)
			base := scanBatch(ref, blocked, false, before)
			got := scanBatch(opt, blocked, true, after)
			if base != want || got > limit {
				t.Fatalf("n=%d blocked=%t: reference %d want %d, prefix %d limit %d", n, blocked, base, want, got, limit)
			}
			if !slices.Equal(before, after) || !slices.Equal(ref.states, opt.states) || (blocked && opt.states[0] != TaskPending) {
				t.Fatalf("n=%d blocked=%t: changed dispatch order or final state", n, blocked)
			}
		}
	}
}

func BenchmarkDAGScan(b *testing.B) {
	for _, n := range []int{32, 1024, 4096} {
		for _, workload := range []string{"wide", "blocked"} {
			for _, mode := range []string{"reference", "prefix"} {
				b.Run(fmt.Sprintf("%s/%d/%s", workload, n, mode), func(b *testing.B) {
					s := &dagScheduler{states: make([]TaskStatus, n)}
					b.ReportAllocs()
					var visits int
					for b.Loop() {
						visits = scanBatch(s, workload == "blocked", mode == "prefix", nil)
					}
					b.ReportMetric(float64(visits), "visits/op")
				})
			}
		}
	}
}
