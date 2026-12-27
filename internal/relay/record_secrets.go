//go:build tincan_record

package relay

import (
	"container/list"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/mvanhorn/agent-tincan/internal/wake"
	"github.com/mvanhorn/agent-tincan/internal/webhooksign"
)

const (
	// minFindable is the shortest secret looked for inside other text. A
	// shorter one would match ordinary words.
	minFindable = 8
	// maxGuestSecret is the longest value of a stranger's that gets a
	// stand-in of its own. No secret the relay deals in is that long.
	maxGuestSecret = 4 << 10
	// maxGuests and maxGuestBytes bound what is remembered of values that
	// strangers can send and of one-time values, which a page that polls gets
	// all day. The one not used for longest is forgotten first.
	maxGuests     = 20000
	maxGuestBytes = 16 << 20
	// maxKeptBytes bounds the rest, which only members and the relay itself
	// can add to. Past it the recording ends.
	maxKeptBytes = 32 << 20
)

// secretLine introduces a stand-in in the recording.
type secretLine struct {
	Type    string `json:"type"`
	Kind    string `json:"kind"`
	StandIn string `json:"stand_in"`
	Stored  string `json:"stored,omitempty"`
}

// secret is one value the book remembers.
type secret struct {
	kind    string
	standIn string
	names   []string      // the value as fields hold it
	forms   []string      // what the finder looks for
	host    string        // of an address, for its stand-in's host
	bytes   int           // what remembering it takes
	guest   *list.Element // its place among the guests, nil when it is kept
}

// secretBook gives each secret its stand-in and finds known secrets in text.
// Only the recording's writer uses it.
type secretBook struct {
	secrets map[string]*secret
	count   map[string]int          // per kind
	hosts   map[string]*standInHost // address host -> stand-in host
	fresh   []secretLine            // made since the last line
	own     map[string]bool         // the relay's own host names
	// stored are the token, code and invite hashes in the state copy, and
	// pepper makes an invite's.
	stored map[string]bool
	pepper []byte

	find       finder
	guests     *list.List // of *secret, last used first
	guestBytes int
	keptBytes  int
	// verifiers maps a PKCE challenge to the verifier its stand-in is for.
	verifiers map[string]string
}

// standInHost is the host of stand-in addresses for one real host.
type standInHost struct {
	name string
	uses int
}

func newSecretBook() *secretBook {
	return &secretBook{secrets: map[string]*secret{}, count: map[string]int{}, hosts: map[string]*standInHost{}, own: map[string]bool{},
		stored: map[string]bool{}, guests: list.New(), verifiers: map[string]string{}}
}

// shortLived are the kinds of value that are good once or for minutes.
var shortLived = map[string]bool{kindNonce: true, kindPage: true, kindSession: true, kindState: true, kindVerifier: true,
	kindPKCE: true, kindChallenge: true, kindAuthCode: true, kindEmailTag: true, kindSignature: true}

var standInRE = regexp.MustCompile(`^(whsec_)?tincan-test-`)

// standIn is the value written in place of a secret that is kept as long as
// the recording runs. The same secret gets the same one whatever field it is
// in.
func (b *secretBook) standIn(kind, value string) string { return b.replace(kind, value, false) }

// guestStandIn is standIn for a value a stranger may have sent: it can be
// forgotten, and gets another stand-in when it comes again after that.
func (b *secretBook) guestStandIn(kind, value string) string { return b.replace(kind, value, true) }

func (b *secretBook) replace(kind, value string, guest bool) string {
	if value == "" {
		return ""
	}
	guest = guest || shortLived[kind]
	if s, ok := b.secrets[value]; ok {
		b.use(s, guest)
		return s.standIn
	}
	value = strings.Clone(value) // not the whole body it was part of
	stored := b.storedAs(value)
	// The state knows this one, so it is no stranger's.
	guest = guest && stored == ""
	s := &secret{kind: kind, names: []string{value}, standIn: b.make(kind, value)}
	b.remember(s, value, guest)
	b.fresh = append(b.fresh, secretLine{"secret", kind, s.standIn, stored})
	return s.standIn
}

// hide has scrub replace value, without a line in the recording for it.
func (b *secretBook) hide(kind, value, standIn string) {
	if s, ok := b.secrets[value]; ok {
		b.use(s, true)
	} else if len(value) >= minFindable && len(value) <= maxGuestSecret {
		value = strings.Clone(value)
		b.remember(&secret{kind: kind, names: []string{value}, standIn: standIn}, value, true)
	}
}

// use keeps s, or makes it the guest used last.
func (b *secretBook) use(s *secret, guest bool) {
	switch {
	case s.guest == nil:
	case guest:
		b.guests.MoveToFront(s.guest)
	default:
		b.guests.Remove(s.guest)
		s.guest = nil
		b.guestBytes -= s.bytes
		b.keptBytes += s.bytes
	}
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
func (b *secretBook) make(kind, value string) string {
	name := b.next(kind)
	switch kind {
	case kindURL:
		return b.standInURL(value, name)
	case kindPushEndpoint:
		if u, err := url.Parse(value); err == nil && pushEndpointAllowed(u) {
			return "https://" + u.Host + "/" + name
		}
		return b.standInURL(value, name)
	case kindPushKey:
		if decodeKey(value, 65) {
			seed := sha256.Sum256([]byte(name))
			if k, err := ecdh.P256().NewPrivateKey(seed[:]); err == nil {
				return base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes())
			}
		}
	case kindPushAuth:
		if decodeKey(value, 16) {
			seed := sha256.Sum256([]byte(name))
			return base64.RawURLEncoding.EncodeToString(seed[:16])
		}
	case kindSigning:
		if _, err := webhooksign.ParseSecret(value); err == nil {
			key := base64.StdEncoding.EncodeToString([]byte(name))
			if strings.HasPrefix(value, webhooksign.Prefix) {
				return webhooksign.Prefix + key
			}
			return key
		}
	case kindPKCE, kindVerifier:
		// A challenge comes first and its verifier later: both stand-ins
		// are made from one name, and still match each other.
		challenge := value
		if kind == kindVerifier {
			challenge = s256(value)
			if v, ok := b.verifiers[challenge]; ok {
				return v
			}
		}
		v := "tincan-test-verifier-" + strings.TrimPrefix(name, "tincan-test-"+kind+"-") + "-" + kind + "-long-enough-for-the-rules"
		if kind == kindVerifier {
			return v
		}
		b.verifiers[challenge] = v
		return s256(v)
	case kindNodeKey:
		if strings.HasPrefix(value, "nodekey:") {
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
	host := addressHost(u)
	to, ok := b.hosts[host]
	if !ok {
		to = &standInHost{name: "192.0.2.1"}
		if _, err := netip.ParseAddr(host); err != nil && host != "localhost" && !strings.HasSuffix(host, ".localhost") {
			to.name = fmt.Sprintf("tincan-test-host-%d.invalid", b.count["host"]+1)
			b.count["host"]++
		}
		b.hosts[host] = to
	}
	at := to.name
	if p := u.Port(); p != "" {
		at += ":" + p
	}
	if u.User != nil {
		at = "tincan-test@" + at
	}
	return u.Scheme + "://" + at + "/" + name
}

func addressHost(u *url.URL) string { return strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")) }

// remember makes s, whose secret is value, findable in text.
func (b *secretBook) remember(s *secret, value string, guest bool) {
	look := func(form, with string) {
		if len(form) < minFindable {
			return
		}
		spellings := append(wake.SecretForms(form), url.QueryEscape(form), url.PathEscape(form), html.EscapeString(form))
		slices.Sort(spellings)
		for _, f := range slices.Compact(spellings) {
			b.find.add(f, with)
			s.forms = append(s.forms, f)
			s.bytes += len(f)
		}
	}
	look(value, s.standIn)
	switch s.kind {
	case kindJoinCode, kindLoginCode:
		// Codes are typed in any case.
		for _, v := range []string{strings.ToUpper(strings.TrimSpace(value)), strings.ToLower(strings.TrimSpace(value))} {
			if b.secrets[v] == nil && !slices.Contains(s.names, v) {
				s.names = append(s.names, v)
				look(v, s.standIn)
			}
		}
	case kindSigning:
		// A receiver may echo the key without its prefix, or decoded.
		was := wake.WebhookSecrets(wake.Target{SigningSecret: value}, &url.URL{})
		now := wake.WebhookSecrets(wake.Target{SigningSecret: s.standIn}, &url.URL{})
		for i, v := range was {
			if i < len(now) {
				look(v, now[i])
			}
		}
	case kindURL, kindPushEndpoint:
		u, err := url.Parse(value)
		if err != nil || u.Host == "" {
			break
		}
		to, _ := url.Parse(s.standIn)
		name := strings.TrimPrefix(to.Path, "/")
		// The relay shortens an address to this when it names one in an error.
		if len(u.Path) >= minFindable {
			look(u.Scheme+"://"+u.Host+u.Path, s.standIn)
		}
		for _, v := range wake.WebhookSecrets(wake.Target{}, u) {
			with := name
			if strings.HasPrefix(v, "/") {
				with = "/" + name
			}
			look(v, with)
		}
		if host := addressHost(u); b.hosts[host] != nil {
			s.host = host
			b.hosts[host].uses++
			if name := b.hosts[host].name; strings.Contains(host, ".") && name != "192.0.2.1" && !b.own[host] {
				look(host, name)
			}
		}
	}
	for _, n := range s.names {
		b.secrets[n] = s
		s.bytes += len(n)
	}
	s.bytes += len(s.standIn)
	if !guest {
		b.keptBytes += s.bytes
		return
	}
	s.guest = b.guests.PushFront(s)
	b.guestBytes += s.bytes
	for b.guests.Len() > maxGuests || b.guestBytes > maxGuestBytes {
		b.forget(b.guests.Back().Value.(*secret))
	}
}

func (b *secretBook) forget(s *secret) {
	b.guests.Remove(s.guest)
	b.guestBytes -= s.bytes
	for _, f := range s.forms {
		b.find.remove(f)
	}
	for _, n := range s.names {
		delete(b.secrets, n)
		delete(b.verifiers, n)
	}
	if h := b.hosts[s.host]; h != nil {
		if h.uses--; h.uses == 0 {
			delete(b.hosts, s.host)
		}
	}
}

// scrub replaces every known secret in s, spending from effort.
func (b *secretBook) scrub(s string, effort *int) (string, bool) {
	s, ok := b.find.replace(s, effort)
	if !ok {
		return "", false
	}
	// A request email's tag lets its holder answer that request.
	return emailTagRE.ReplaceAllStringFunc(s, func(t string) string {
		p := emailTagRE.FindStringSubmatch(t)
		if standInRE.MatchString(p[2]) {
			return t
		}
		return "[tincan " + p[1] + "." + b.standIn(kindEmailTag, p[2]) + "]"
	}), true
}

// finder replaces any of a changing set of strings in a text, the longest
// one where several start. Each is at least minFindable long, and is looked
// up by its first minFindable bytes, so what a text costs does not grow with
// the set.
type finder struct {
	heads map[string]*lengths
	all   map[string]*found
}

// lengths are the lengths of the strings with one beginning, longest first.
type lengths struct {
	order []int
	uses  map[int]int
}

type found struct {
	with string
	uses int
}

// add looks for form from now on. What it was first replaced with stays.
func (f *finder) add(form, with string) {
	if f.all == nil {
		f.heads, f.all = map[string]*lengths{}, map[string]*found{}
	}
	if have, ok := f.all[form]; ok {
		have.uses++
		return
	}
	f.all[form] = &found{with, 1}
	l := f.heads[form[:minFindable]]
	if l == nil {
		l = &lengths{uses: map[int]int{}}
		f.heads[strings.Clone(form[:minFindable])] = l
	}
	if l.uses[len(form)]++; l.uses[len(form)] == 1 {
		i, _ := slices.BinarySearchFunc(l.order, len(form), func(a, b int) int { return b - a })
		l.order = slices.Insert(l.order, i, len(form))
	}
}

func (f *finder) remove(form string) {
	have := f.all[form]
	if have.uses--; have.uses > 0 {
		return
	}
	delete(f.all, form)
	head := form[:minFindable]
	l := f.heads[head]
	if l.uses[len(form)]--; l.uses[len(form)] > 0 {
		return
	}
	delete(l.uses, len(form))
	i, _ := slices.BinarySearchFunc(l.order, len(form), func(a, b int) int { return b - a })
	if l.order = slices.Delete(l.order, i, i+1); len(l.order) == 0 {
		delete(f.heads, head)
	}
}

// replace gives up when comparing has cost more than effort has left. Only
// text made to be slow does that.
func (f *finder) replace(s string, effort *int) (string, bool) {
	var out strings.Builder
	from := 0
next:
	for i := 0; i+minFindable <= len(s); {
		if l := f.heads[s[i:i+minFindable]]; l != nil {
			for _, n := range l.order {
				if i+n > len(s) {
					continue
				}
				if *effort -= n; *effort < 0 {
					return "", false
				}
				if have, ok := f.all[s[i:i+n]]; ok {
					out.WriteString(s[from:i])
					out.WriteString(have.with)
					i += n
					from = i
					continue next
				}
			}
		}
		i++
	}
	if from == 0 {
		return s, true
	}
	out.WriteString(s[from:])
	return out.String(), true
}
