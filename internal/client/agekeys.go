package client

import (
	"context"
	"errors"
	"net/url"
	"strings"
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

// maxAgeKey bounds a public key. A post-quantum age recipient is about 2,000
// characters.
const maxAgeKey = 4096

// bech32Chars is the bech32 data alphabet age recipients are written in.
const bech32Chars = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

// CheckAgeKey accepts a post-quantum age recipient, lower case: age1pq1...
// for a key file, age1tagpq1... for a hardware key. It checks the shape only;
// age checks the key in full when it encrypts to it.
func CheckAgeKey(key string) error {
	data, ok := strings.CutPrefix(key, "age1tagpq1")
	if !ok {
		data, ok = strings.CutPrefix(key, "age1pq1")
	}
	switch {
	case !ok:
		return errors.New("not a post-quantum age public key: it must start with age1pq1 or age1tagpq1")
	case len(key) > maxAgeKey || len(data) < 100:
		return errors.New("not a post-quantum age public key: wrong length")
	case strings.Trim(data, bech32Chars) != "":
		return errors.New("not a post-quantum age public key: unexpected character")
	}
	return nil
}

// SetAgeKey gives the relay this agent's age public key.
func SetAgeKey(ctx context.Context, c Rawer, key string) error {
	return ageKeyErr(c.Raw(ctx, "PUT", "/v1/agents/self/age-key", map[string]string{"key": key}, nil))
}

// ClearAgeKey removes this agent's age public key from the relay.
func ClearAgeKey(ctx context.Context, c Rawer) error {
	return ageKeyErr(c.Raw(ctx, "DELETE", "/v1/agents/self/age-key", nil, nil))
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
