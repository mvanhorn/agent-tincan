//go:build tincan_record

package relay

import (
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/netip"
	"net/url"
	"regexp"
	"strings"

	"github.com/mvanhorn/agent-tincan/internal/webhooksign"
)

// minFindable is the shortest secret looked for inside other text. A
// shorter one would match ordinary words.
const minFindable = 8

// maxShortLived bounds how many one-time values are remembered. A page that
// polls gets new ones all day, and none is good for longer than minutes.
const maxShortLived = 20000

// secretLine introduces a stand-in in the recording.
type secretLine struct {
	Type    string `json:"type"`
	Kind    string `json:"kind"`
	StandIn string `json:"stand_in"`
	Stored  string `json:"stored,omitempty"`
}

// secretBook gives each secret its stand-in and finds known secrets in text.
type secretBook struct {
	standIns map[string]string // secret -> stand-in
	count    map[string]int    // per kind
	hosts    map[string]string // address host -> stand-in host
	fresh    []secretLine      // made since the last line
	own      map[string]bool   // the relay's own host names
	// stored are the token, code and invite hashes in the state copy, and
	// pepper makes an invite's.
	stored map[string]bool
	pepper []byte

	// short are one-time values made of token characters: found by word,
	// oldest forgotten first. The rest are found anywhere, by replacer.
	short    map[string]string
	order    []string
	pairs    []string
	replacer *strings.Replacer
	// verifiers maps a PKCE challenge to the verifier its stand-in is for.
	verifiers map[string]string
}

func newSecretBook() *secretBook {
	return &secretBook{standIns: map[string]string{}, count: map[string]int{}, hosts: map[string]string{}, own: map[string]bool{},
		stored: map[string]bool{}, short: map[string]string{}, verifiers: map[string]string{}}
}

var shortLived = map[string]bool{kindNonce: true, kindPage: true, kindSession: true, kindState: true, kindVerifier: true,
	kindPKCE: true, kindChallenge: true, kindAuthCode: true, kindEmailTag: true}

var (
	wordRE     = regexp.MustCompile(`[A-Za-z0-9_-]{8,}`)
	onlyWordRE = regexp.MustCompile(`^[A-Za-z0-9_-]{8,}$`)
	standInRE  = regexp.MustCompile(`^(whsec_)?tincan-test-`)
)

// standIn is the value written in place of secret. The same secret gets the
// same one whatever field it is in.
func (b *secretBook) standIn(kind, secret string) string {
	if secret == "" {
		return ""
	}
	if s, ok := b.standIns[secret]; ok {
		return s
	}
	made := b.make(kind, secret)
	b.remember(kind, secret, made)
	b.fresh = append(b.fresh, secretLine{"secret", kind, made, b.storedAs(secret)})
	return made
}

// storedAs is the hash the state copy holds for secret, if any.
func (b *secretBook) storedAs(secret string) string {
	upper := strings.ToUpper(strings.TrimSpace(secret))
	for _, h := range []string{hashHex(secret), hashHex(upper), inviteHash(b.pepper, upper)} {
		if b.stored[h] {
			return h
		}
	}
	return ""
}

func hashHex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func (b *secretBook) next(kind string) string {
	b.count[kind]++
	return "tincan-test-" + kind + "-" + standInNumber(b.count[kind])
}

// make builds a stand-in that passes the checks the real value passes.
func (b *secretBook) make(kind, secret string) string {
	name := b.next(kind)
	switch kind {
	case kindURL:
		return b.standInURL(secret, name)
	case kindPushEndpoint:
		if u, err := url.Parse(secret); err == nil && pushEndpointAllowed(u) {
			return "https://" + u.Host + "/" + name
		}
		return b.standInURL(secret, name)
	case kindPushKey:
		if decodeKey(secret, 65) {
			seed := sha256.Sum256([]byte(name))
			if k, err := ecdh.P256().NewPrivateKey(seed[:]); err == nil {
				return base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes())
			}
		}
	case kindPushAuth:
		if decodeKey(secret, 16) {
			seed := sha256.Sum256([]byte(name))
			return base64.RawURLEncoding.EncodeToString(seed[:16])
		}
	case kindSigning:
		if _, err := webhooksign.ParseSecret(secret); err == nil {
			key := base64.StdEncoding.EncodeToString([]byte(name))
			if strings.HasPrefix(secret, webhooksign.Prefix) {
				return webhooksign.Prefix + key
			}
			return key
		}
	case kindPKCE, kindVerifier:
		// A challenge comes first and its verifier later: both stand-ins
		// are made from one name, and still match each other.
		challenge := secret
		if kind == kindVerifier {
			challenge = s256(secret)
			if v, ok := b.verifiers[challenge]; ok {
				return v
			}
		}
		v := "tincan-test-verifier-" + strings.TrimPrefix(name, "tincan-test-"+kind+"-") + "-" + kind + "-long-enough-for-the-rules"
		b.verifiers[challenge] = v
		if kind == kindVerifier {
			return v
		}
		return s256(v)
	case kindNodeKey:
		if strings.HasPrefix(secret, "nodekey:") {
			return "nodekey:" + name
		}
	}
	return name
}

func s256(v string) string {
	h := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// standInURL keeps what the relay's address checks look at: the scheme, a
// port, whether there is user info, and whether the host is a public name.
func (b *secretBook) standInURL(raw, name string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return name
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	to, ok := b.hosts[host]
	if !ok {
		_, ipErr := netip.ParseAddr(host)
		if ipErr == nil || host == "localhost" || strings.HasSuffix(host, ".localhost") {
			to = "192.0.2.1"
		} else {
			to = fmt.Sprintf("tincan-test-host-%d.invalid", len(b.hosts)+1)
			if len(host) >= minFindable && strings.Contains(host, ".") && !b.own[host] {
				b.find(host, to)
			}
		}
		b.hosts[host] = to
	}
	if p := u.Port(); p != "" {
		to += ":" + p
	}
	if u.User != nil {
		to = "tincan-test@" + to
	}
	// The relay shortens an address to this when it names one in an error.
	if clean := u.Scheme + "://" + u.Host + u.Path; len(u.Path) >= minFindable {
		b.find(clean, u.Scheme+"://"+to+"/"+name)
		b.find(u.Path, "/"+name)
	}
	for _, vs := range u.Query() {
		for _, v := range vs {
			b.find(v, name)
		}
	}
	return u.Scheme + "://" + to + "/" + name
}

// remember makes secret findable in text.
func (b *secretBook) remember(kind, secret, standIn string) {
	if shortLived[kind] && onlyWordRE.MatchString(secret) {
		b.standIns[secret] = standIn
		b.short[secret] = standIn
		b.order = append(b.order, secret)
		if len(b.order) > maxShortLived {
			old := b.order[0]
			b.order = b.order[1:]
			delete(b.short, old)
			delete(b.standIns, old)
		}
		return
	}
	b.standIns[secret] = standIn
	b.find(secret, standIn)
	// Codes are typed in any case.
	if kind == kindJoinCode || kind == kindLoginCode {
		for _, s := range []string{strings.ToUpper(strings.TrimSpace(secret)), strings.ToLower(strings.TrimSpace(secret))} {
			if _, ok := b.standIns[s]; !ok {
				b.standIns[s] = standIn
				b.find(s, standIn)
			}
		}
	}
	if key, ok := strings.CutPrefix(secret, webhooksign.Prefix); ok {
		b.find(key, strings.TrimPrefix(standIn, webhooksign.Prefix))
	}
}

// find has scrub replace s, and s as it looks inside a URL, HTML or JSON.
func (b *secretBook) find(s, with string) {
	if len(s) < minFindable {
		return
	}
	quoted, _ := json.Marshal(s)
	seen := map[string]bool{}
	for _, form := range []string{s, url.QueryEscape(s), url.PathEscape(s), html.EscapeString(s), strings.Trim(string(quoted), `"`)} {
		if !seen[form] {
			seen[form] = true
			b.pairs = append(b.pairs, form, with)
		}
	}
	b.replacer = nil
}

// scrub replaces every known secret in s.
func (b *secretBook) scrub(s string) string {
	if len(s) < minFindable {
		return s
	}
	if len(b.pairs) > 0 {
		if b.replacer == nil {
			b.replacer = longestFirst(b.pairs)
		}
		s = b.replacer.Replace(s)
	}
	// A request email's tag lets its holder answer that request.
	s = emailTagRE.ReplaceAllStringFunc(s, func(t string) string {
		p := emailTagRE.FindStringSubmatch(t)
		if standInRE.MatchString(p[2]) {
			return t
		}
		return "[tincan " + p[1] + "." + b.standIn(kindEmailTag, p[2]) + "]"
	})
	return wordRE.ReplaceAllStringFunc(s, func(w string) string {
		if with, ok := b.short[w]; ok {
			return with
		}
		return w
	})
}
