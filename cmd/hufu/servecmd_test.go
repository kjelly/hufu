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

func TestServeListenAddress(t *testing.T) {
	command := newServeCommand()
	defaultHost := command.Flags().Lookup("host").DefValue
	for _, tc := range []struct {
		name, host, network, address string
		port                         int
	}{
		{name: "default", host: defaultHost, port: 8484, network: "tcp4", address: "127.0.0.1:8484"},
		{name: "all IPv4 interfaces", host: "0.0.0.0", port: 9000, network: "tcp4", address: "0.0.0.0:9000"},
		{name: "IPv6", host: "::1", port: 9000, network: "tcp6", address: "[::1]:9000"},
		{name: "empty address", host: "", port: 9000},
		{name: "address already has port", host: "127.0.0.1:9000", port: 9000},
		{name: "invalid port", host: "127.0.0.1", port: 65536},
	} {
		t.Run(tc.name, func(t *testing.T) {
			network, address, err := webListenAddress(tc.host, tc.port)
			if tc.address == "" {
				if err == nil {
					t.Fatal("expected an invalid listen address to be rejected")
				}
				return
			}
			if err != nil || network != tc.network || address != tc.address {
				t.Fatalf("listen address = (%q, %q, %v), want (%q, %q, nil)", network, address, err, tc.network, tc.address)
			}
		})
	}
}
