package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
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
	if _, err := LoadAgeIdentity(filepath.Join(filepath.Dir(path), "muse.age-key")); err != nil {
		t.Fatal(err)
	}
	// A rejoin may be saving the config, so a background check never does.
	if saved, err := loadSavedConfig(path); err != nil || saved.RelayKey != "" {
		t.Fatalf("the background check wrote the config: %+v, %v", saved, err)
	}
	// Only this client's own three calls count as responses, so what it
	// knows of its held claims is never replaced by a background one.
	if _, seq := r.Held(); seq != 3 {
		t.Fatalf("responses on the client = %d, want 3", seq)
	}
}

// Many first uses at once make one key, and all of them use it.
func TestAgeIdentityIsMadeOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "muse.age-key")
	var ids [8]*age.HybridIdentity
	var errs [8]error
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() { ids[i], errs[i] = ensureAgeIdentity(path) })
	}
	wg.Wait()
	want, err := LoadAgeIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		if errs[i] != nil || id.String() != want.String() {
			t.Fatalf("use %d got another key, or %v", i, errs[i])
		}
	}
	if files, err := os.ReadDir(filepath.Dir(path)); err != nil || len(files) != 1 {
		t.Fatalf("left behind: %v, %v", files, err)
	}
}

// The background check gives a guest no key, since the relay would refuse it,
// nor an agent that rejoined another relay while the check ran.
func TestAgeKeyCheckSendsNone(t *testing.T) {
	t.Setenv("TINCAN_RELAY", "")
	for name, moved := range map[string]bool{"guest": false, "rejoined": true} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "client.json")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/v1/whoami" {
					t.Errorf("sent %s %s", r.Method, r.URL.Path)
				}
				if !moved {
					_, _ = w.Write([]byte(`{"name":"muse"}`))
					return
				}
				if err := SaveConfigTo(path, Config{Relay: "http://127.0.0.1:1", Agent: "muse"}); err != nil {
					t.Error(err)
				}
				_, _ = w.Write([]byte(`{"name":"muse","relay_key":"k"}`))
			}))
			defer srv.Close()
			if err := SaveConfigTo(path, Config{Relay: srv.URL, Agent: "muse"}); err != nil {
				t.Fatal(err)
			}
			r, err := NewRelayForFile(Config{Relay: srv.URL, Agent: "muse"}, path)
			if err != nil {
				t.Fatal(err)
			}
			r.checkAgeKey(t.Context())
			if _, err := os.Stat(filepath.Join(filepath.Dir(path), "muse.age-key")); !os.IsNotExist(err) {
				t.Fatalf("made a key: %v", err)
			}
		})
	}
}

// The background check does not look for a moved relay, which would save the
// address it finds: the calls the agent makes do that.
func TestAgeKeyCheckDoesNotSearch(t *testing.T) {
	t.Setenv("TINCAN_RELAY", "")
	path := filepath.Join(t.TempDir(), "client.json")
	r, err := NewRelayForFile(Config{Relay: deadURL(t), Agent: "muse", RelayKey: "k"}, path)
	if err != nil {
		t.Fatal(err)
	}
	r.findRelays = func(context.Context, string) []string { t.Error("searched"); return nil }
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	r.checkAgeKey(ctx)
}
