package main

import (
	"reflect"
	"testing"

	"github.com/kjelly/hufu/internal/team"
)

func assertResumedCloseout(t *testing.T, before, after []*team.TodoItem, repeated bool) {
	t.Helper()
	report := func(items []*team.TodoItem) *team.TodoItem {
		t.Helper()
		var found *team.TodoItem
		for _, item := range items {
			if item.ContractID != "finish-finding-review" {
				continue
			}
			if found != nil || item.ExecutionReceipt == nil {
				t.Fatal("expected a single closeout with its receipt")
			}
			found = item
		}
		if found == nil {
			t.Fatal("missing closeout")
		}
		return found
	}
	old, current := report(before), report(after)
	if !repeated || current.ID != old.ID || !reflect.DeepEqual(old.ExecutionReceipt, current.ExecutionReceipt) ||
		!reflect.DeepEqual(old.ExecutionReceipts, current.ExecutionReceipts) {
		t.Fatal("duplicate request on resume did not preserve the original closeout")
	}
}
