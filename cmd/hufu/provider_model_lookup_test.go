package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLookupProviderModelClassifiesProviderAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   providerModelPresence
	}{
		{name: "described model is served", status: http.StatusOK, body: `{"id":"unlisted","object":"model"}`, want: providerModelServed},
		{name: "not found is missing", status: http.StatusNotFound, body: `{"error":{"message":"model not found"}}`, want: providerModelMissing},
		{name: "server error is unconfirmed", status: http.StatusInternalServerError, want: providerModelUnconfirmed},
		{name: "unsupported method is unconfirmed", status: http.StatusMethodNotAllowed, want: providerModelUnconfirmed},
		{name: "unauthorized is unconfirmed", status: http.StatusUnauthorized, want: providerModelUnconfirmed},
		{name: "rejected name is unconfirmed", status: http.StatusBadRequest, body: `{"error":{"message":"invalid model name"}}`, want: providerModelUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.Method != http.MethodGet || request.URL.EscapedPath() != "/v1/models/org%2Funlisted:cloud%3Fx" {
					t.Errorf("request = %s %s", request.Method, request.URL.EscapedPath())
				}
				if got := request.Header.Get("Authorization"); got != "Bearer fixture-key" {
					t.Errorf("authorization = %q", got)
				}
				writer.WriteHeader(tc.status)
				_, _ = writer.Write([]byte(tc.body))
			}))
			defer server.Close()
			if got := lookupProviderModel(t.Context(), server.URL+"/v1/", "fixture-key", "org/unlisted:cloud?x"); got != tc.want {
				t.Fatalf("presence = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestLookupProviderModelUnreachableProviderIsUnconfirmed(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()
	if got := lookupProviderModel(t.Context(), url, "", "unlisted"); got != providerModelUnconfirmed {
		t.Fatalf("presence = %d, want unconfirmed", got)
	}
}

func TestProviderModelLookupAsksOncePerModel(t *testing.T) {
	requests := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests[request.URL.Path]++
		if request.URL.Path == "/models/served" {
			_, _ = writer.Write([]byte(`{"id":"served"}`))
			return
		}
		http.NotFound(writer, request)
	}))
	defer server.Close()
	lookup := providerModelLookup(t.Context(), server.URL, "")
	for range 3 {
		if lookup("served") != providerModelServed || lookup("absent") != providerModelMissing {
			t.Fatal("lookup changed its answer")
		}
	}
	if requests["/models/served"] != 1 || requests["/models/absent"] != 1 {
		t.Fatalf("requests = %v, want one per model", requests)
	}
}
