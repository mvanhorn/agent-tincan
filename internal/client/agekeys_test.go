package client

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// A client that keeps running sends its key without checking relay info
// again: not at first, once when it is due, and then not until it is due
// again.
func TestRunningClientSendsItsAgeKey(t *testing.T) {
	t.Setenv("TINCAN_RELAY", "")
	puts := make(chan struct{}, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" && r.URL.Path == ageKeyPath {
			puts <- struct{}{}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = w.Write([]byte(`{"name":"muse","relay_key":"k"}`))
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "client.json")
	cfg := Config{Relay: srv.URL, Agent: "muse"}
	if err := SaveConfigTo(path, cfg); err != nil {
		t.Fatal(err)
	}
	r, err := NewRelayForFile(cfg, path)
	if err != nil {
		t.Fatal(err)
	}
	call := func() {
		t.Helper()
		if err := r.Raw(t.Context(), "GET", "/v1/whoami", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	sent := func(wait time.Duration) bool {
		select {
		case <-puts:
			return true
		case <-time.After(wait):
			return false
		}
	}
	call()
	if sent(100 * time.Millisecond) {
		t.Fatal("a new client sent its key on its first call")
	}
	r.ageKeyAt.Store(time.Now().Add(-ageKeyEvery).UnixNano())
	call()
	if !sent(10 * time.Second) {
		t.Fatal("a client that was due did not send its key")
	}
	call()
	if sent(100 * time.Millisecond) {
		t.Fatal("the key was sent again before it was due")
	}
	// Only this client's own three calls count as responses, so what it
	// knows of its held claims is never replaced by a background one.
	if _, seq := r.Held(); seq != 3 {
		t.Fatalf("responses on the client = %d, want 3", seq)
	}
}
