package client

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"filippo.io/age"
)

// AgeKey is one teammate's age public key as an admin sees it.
type AgeKey struct {
	Agent string `json:"agent"`
	// Node is the machine that reported the key, as WhoIs saw it.
	Node string `json:"node"`
	Key  string `json:"key"`
}

// AgeKeyMissing is an agent on the team with no key to list, and why.
type AgeKeyMissing struct {
	Agent string `json:"agent"`
	Why   string `json:"why"`
}

// AgeKeyList is the keys of the agents asked for, the agents among them
// without one, and the names not on the team.
type AgeKeyList struct {
	Keys    []AgeKey        `json:"keys"`
	Missing []AgeKeyMissing `json:"missing,omitempty"`
	Unknown []string        `json:"unknown,omitempty"`
}

// ErrAgeKeysUnsupported identifies a relay that predates age keys.
var ErrAgeKeysUnsupported = errors.New("the relay does not store age keys; upgrade the relay")

// ErrAgeKeyNoConfig is for a client that has no saved config to keep a key
// beside, or whose config names no agent.
var ErrAgeKeyNoConfig = errors.New("no saved config for this agent: run tincan rejoin with TINCAN_RELAY unset")

const ageKeyPath = "/v1/agents/self/age-key"

// CheckAgeKey accepts a post-quantum age recipient (age1pq1...), and no
// other kind, so every secret encrypted to the team is post-quantum.
func CheckAgeKey(key string) error {
	r, err := age.ParseHybridRecipient(key)
	if err != nil || r.String() != key {
		return errors.New("not a post-quantum age public key")
	}
	return nil
}

// SetAgeKey gives the relay this agent's age public key.
func SetAgeKey(ctx context.Context, c Rawer, key string) error {
	return ageKeyErr(c.Raw(ctx, "PUT", ageKeyPath, map[string]string{"key": key}, nil))
}

// AgeIdentityPath is the file that holds agent's age private key: beside the
// agent's config, in the format age-keygen writes.
func AgeIdentityPath(configPath, agent string) (string, error) {
	if agent == "" || agent == "." || agent == ".." || strings.ContainsAny(agent, `/\`) || filepath.Base(agent) != agent {
		return "", fmt.Errorf("invalid agent name %q", agent)
	}
	return filepath.Join(filepath.Dir(configPath), agent+".age-key"), nil
}

// LoadAgeIdentity reads the age private key at path.
func LoadAgeIdentity(path string) (*age.HybridIdentity, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(raw)) {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		id, err := age.ParseHybridIdentity(line)
		if err != nil {
			// The parse error could quote the key.
			return nil, fmt.Errorf("%s is not a post-quantum age private key", path)
		}
		return id, nil
	}
	return nil, fmt.Errorf("%s holds no age private key", path)
}

// ensureAgeIdentity is LoadAgeIdentity, making the key first when path does
// not exist. It never replaces a file: of two processes that start at once,
// one makes the key and both use it. A disk without hard links gets no key.
func ensureAgeIdentity(path string) (*age.HybridIdentity, error) {
	if id, err := LoadAgeIdentity(path); !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		return nil, err
	}
	// Written whole beside path, then linked there, which fails if the file
	// exists: a crash or a second process never leaves or sees half a key.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tincan-*") // 0600
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	_, err = fmt.Fprintf(tmp, "# created by tincan: %s\n# public key: %s\n%s\n", time.Now().UTC().Format(time.RFC3339), id.Recipient(), id)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return nil, err
	}
	if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return LoadAgeIdentity(path)
}

// SyncAgeKey gives the relay the age public key of the agent whose config r
// was built from, making the key on first use. The private key stays in its
// file. It tries once, since the next refresh tries again.
func SyncAgeKey(ctx context.Context, r *Relay) error {
	if r.configFile == "" || r.agent == "" {
		return ErrAgeKeyNoConfig
	}
	path, err := AgeIdentityPath(r.configFile, r.agent)
	if err != nil {
		return err
	}
	id, err := ensureAgeIdentity(path)
	if err != nil {
		return err
	}
	return ageKeyErr(r.callOnce(ctx, r.api, "PUT", ageKeyPath, map[string]string{"key": id.Recipient().String()}, nil))
}

// ageKeyEvery is how often a running client checks its age public key.
const ageKeyEvery = time.Hour

// refreshAgeKey runs checkAgeKey in the background when it is due. A command
// is gone before then; a service, listener or MCP server, which checks its
// relay info only at startup, gets its key this way. It uses a client of its
// own, made from the saved config: a response on r would replace what r knows
// of its held claims (noteHeld), and r may be talking to a relay the config
// does not name.
func (r *Relay) refreshAgeKey() {
	at, now := r.ageKeyAt.Load(), time.Now().UnixNano()
	if r.configFile == "" || now-at < int64(ageKeyEvery) || !r.ageKeyAt.CompareAndSwap(at, now) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cfg, err := LoadConfigFrom(r.configFile)
		if err != nil {
			return
		}
		if own, err := NewRelayForFile(cfg, r.configFile); err == nil {
			own.checkAgeKey(ctx)
		}
	}()
}

// checkAgeKey is SyncAgeKey, unless the agent is a guest, which gets no relay
// key and is refused an age key, or its config now names another relay. It
// never writes the config, which a rejoin may be replacing, so it makes each
// call once: a retry can search for a moved relay, and saves the address it
// finds.
func (r *Relay) checkAgeKey(ctx context.Context) {
	var me struct {
		RelayKey string `json:"relay_key"`
	}
	if err := r.callOnce(ctx, r.api, "GET", "/v1/whoami", nil, &me); err != nil || me.RelayKey == "" {
		return
	}
	c, err := loadSavedConfig(r.configFile)
	if err != nil || strings.TrimRight(c.Relay, "/") != r.Base() {
		return
	}
	_ = SyncAgeKey(ctx, r)
}

// AgeKeys lists the age public keys of agents, or of room's members (admin
// devices only).
func AgeKeys(ctx context.Context, c Rawer, agents []string, room string) (AgeKeyList, error) {
	q := url.Values{}
	if room != "" {
		q.Set("room", room)
	} else {
		q.Set("agents", strings.Join(agents, ","))
	}
	var out AgeKeyList
	err := c.Raw(ctx, "GET", "/v1/admin/age-keys?"+q.Encode(), nil, &out)
	return out, ageKeyErr(err)
}

// ageKeyErr names a relay that has no age key routes: the mux answers a
// plain-text 404, where the routes' own 404 is JSON.
func ageKeyErr(err error) error {
	if IsOlderRelay(err) {
		return ErrAgeKeysUnsupported
	}
	return err
}
