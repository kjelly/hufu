package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/webui"
)

func TestWebProgressReadsSplitJSONL(t *testing.T) {
	var updates []webui.Update
	progress := webProgress{update: func(update webui.Update) { updates = append(updates, update) }}
	for _, chunk := range []string{
		"plain diagnostic\n{\"type\":\"invocation_identity\",",
		"\"invocation_id\":\"inv-123\"}\n" + strings.Repeat("x", 65<<10),
		"\n{\"type\":\"task_result_ready\",\"agent\":\"reviewer\"}\n",
	} {
		if size, err := progress.Write([]byte(chunk)); err != nil || size != len(chunk) {
			t.Fatalf("Write = %d, %v", size, err)
		}
	}
	want := []webui.Update{
		{InvocationID: "inv-123", Progress: "invocation_identity"},
		{Progress: "task_result_ready reviewer"},
	}
	if !slices.Equal(updates, want) {
		t.Fatalf("updates = %+v, want %+v", updates, want)
	}
}
