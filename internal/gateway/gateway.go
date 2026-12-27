package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/mcpserver"
	"github.com/mvanhorn/agent-tincan/internal/relay"
)

// Gateway serves the public MCP endpoint and OAuth for virtual agents.
type Gateway struct {
	base    string // public base URL, e.g. https://tincan-gateway.tail1234.ts.net
	oauth   *OAuth
	relay   http.Handler // the relay's agent API, called in-process
	version string
	a2aFile string    // the a2a.json that says who is published, "" for none
	events  *EventHub // optional MCP Events hub for /mcp

	mu       sync.Mutex
	failures []time.Time // recent bad login codes, for lockout
	servers  sync.Map    // agent name -> *mcp.Server, built once per agent
}

// New builds a gateway. relay is the relay's agent API handler; requests are
// forwarded to it in-process with a virtual remote address after the bearer
// token checks out, so the relay attributes them to the token's agent.
func New(base string, oauth *OAuth, relay http.Handler, version string) *Gateway {
	return &Gateway{base: strings.TrimRight(base, "/"), oauth: oauth, relay: relay, version: version}
}

// SetEvents attaches an EventHub to serve MCP Events on /mcp.
func (g *Gateway) SetEvents(h *EventHub) { g.events = h }

// mcpMaxBodyBytes admits the largest base64-encoded attachment plus a
// bounded JSON envelope. The MCP SDK and outer HTTP handler share it.
func mcpMaxBodyBytes() int64 {
	return ((client.MaxAttachmentBytes+2)/3)*4 + (64 << 10)
}

// Handler is the public handler. Anything not listed here is 404.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", g.protectedResource)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", g.protectedResource)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", g.authServer)
	mux.HandleFunc("POST /register", g.register)
	mux.HandleFunc("GET /authorize", g.authorizePage)
	mux.HandleFunc("POST /authorize", g.authorizeSubmit)
	mux.HandleFunc("POST /token", g.token)
	mcpHandler := mcp.NewStreamableHTTPHandler(g.serverFor, &mcp.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: mcpMaxBodyBytes()})
	mux.Handle("/mcp", g.requireToken(g.refuseGuests(mcpTransferDeadline(g.eventsMiddleware(mcpHandler)))))
	mux.HandleFunc("GET /.well-known/agent-card.json", g.rootCard)
	mux.HandleFunc("GET /a2a/{teammate}/.well-known/agent-card.json", g.teammateCard)
	mux.Handle("POST /a2a/{teammate}", g.whenPublished(g.requireToken(http.HandlerFunc(g.a2a))))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		maxBody := client.Defaults(client.RelayAPI).MaxBodyBytes
		if r.URL.Path == "/mcp" {
			// A 10 MiB file grows by a third when base64 encoded. Keep
			// every other public endpoint on the ordinary request cap.
			maxBody = mcpMaxBodyBytes()
		}
		client.LimitBody(w, r, maxBody)
		mux.ServeHTTP(w, r)
	})
}

// The normal server deadlines still apply to requests within the old MCP
// body limit. Larger POST bodies can carry files. The JSON-RPC tool name is
// not known until the body is read, so qualify by size after authentication.
func mcpTransferDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			limit := client.Defaults(client.RelayAPI).MaxBodyBytes
			extend := func() {
				rc := http.NewResponseController(w)
				deadline := time.Now().Add(client.AttachmentTimeout)
				_ = rc.SetReadDeadline(deadline)
				_ = rc.SetWriteDeadline(deadline)
			}
			switch {
			case r.ContentLength > limit && r.ContentLength <= mcpMaxBodyBytes():
				extend()
			case r.ContentLength < 0:
				r.Body = &mcpTransferBody{ReadCloser: r.Body, remaining: limit, extend: extend}
			}
		}
		next.ServeHTTP(w, r)
	})
}

type mcpTransferBody struct {
	io.ReadCloser
	remaining int64
	extend    func()
}

func (b *mcpTransferBody) Read(p []byte) (int, error) {
	if b.extend != nil && int64(len(p)) > b.remaining+1 {
		p = p[:b.remaining+1]
	}
	n, err := b.ReadCloser.Read(p)
	if b.extend != nil {
		b.remaining -= int64(n)
		if b.remaining < 0 {
			b.extend()
			b.extend = nil
		}
	}
	return n, err
}

type (
	agentKey     struct{}
	clientIDKey  struct{}
	tokenHashKey struct{}
)

func (g *Gateway) requireToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		trimmed := strings.TrimSpace(tok)
		agent, clientID, err := "", "", error(nil)
		if ok {
			agent, clientID, err = g.oauth.ValidateToken(r.Context(), trimmed)
		}
		if !ok || err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+g.base+`/.well-known/oauth-protected-resource"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		relay.NoteAgent(r.Context(), agent)
		ctx := context.WithValue(r.Context(), agentKey{}, agent)
		ctx = context.WithValue(ctx, clientIDKey{}, clientID)
		ctx = context.WithValue(ctx, tokenHashKey{}, hash(trimmed))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// serverFor returns the MCP server whose relay calls are attributed to the
// token's agent, building it on first use.
func (g *Gateway) serverFor(r *http.Request) *mcp.Server {
	agent, _ := r.Context().Value(agentKey{}).(string)
	if s, ok := g.servers.Load(agent); ok {
		return s.(*mcp.Server)
	}
	s, _ := g.servers.LoadOrStore(agent, mcpserver.New(g.relayFor(agent), g.version, mcpserver.RemoteFiles()))
	return s.(*mcp.Server)
}

// relayFor is a relay client whose calls the relay attributes to agent.
func (g *Gateway) relayFor(agent string) *client.Relay {
	return client.NewRelayHTTP("http://tincan-relay", &http.Client{Transport: inProcess{h: g.relay, addr: identity.VirtualAddr(agent)}})
}

// inProcess serves relay calls without a network hop, stamping the virtual
// remote address the relay's resolver maps to the agent.
type inProcess struct {
	h    http.Handler
	addr string
}

func (t inProcess) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.RemoteAddr = t.addr
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func (g *Gateway) protectedResource(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 g.base + "/mcp",
		"authorization_servers":    []string{g.base},
		"bearer_methods_supported": []string{"header"},
	})
}

func (g *Gateway) authServer(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                g.base,
		"authorization_endpoint":                g.base + "/authorize",
		"token_endpoint":                        g.base + "/token",
		"registration_endpoint":                 g.base + "/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
	})
}

// Limits on the public, unauthenticated registration endpoint.
const (
	registerMaxBody     = 16 << 10
	registerMaxRedirect = 5
	redirectMaxLen      = 2048
)

func (g *Gateway) register(w http.ResponseWriter, r *http.Request) {
	client.LimitBody(w, r, registerMaxBody)
	var in struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || len(in.RedirectURIs) == 0 {
		oauthErr(w, "invalid_client_metadata", "redirect_uris required")
		return
	}
	if len(in.RedirectURIs) > registerMaxRedirect {
		oauthErr(w, "invalid_client_metadata", "at most 5 redirect_uris")
		return
	}
	for _, u := range in.RedirectURIs {
		if len(u) > redirectMaxLen {
			oauthErr(w, "invalid_redirect_uri", "redirect URI too long")
			return
		}
		if !validRedirect(u) {
			oauthErr(w, "invalid_redirect_uri", "redirect URIs must be https (or http on localhost)")
			return
		}
	}
	id, err := g.oauth.RegisterClient(r.Context(), strings.Join(in.RedirectURIs, "\n"))
	if errors.Is(err, ErrTooManyClients) {
		oauthErrStatus(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many registered clients; try again later")
		return
	}
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id": id, "redirect_uris": in.RedirectURIs, "client_name": in.ClientName,
		"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	})
}

func validRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return u.Scheme == "https" || (u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1"))
}

var loginPage = template.Must(template.New("login").Parse(`<!doctype html>
<html><head><meta name="viewport" content="width=device-width,initial-scale=1"><title>Agent Tincan</title>
<style>body{font:16px system-ui;max-width:28rem;margin:4rem auto;padding:0 1rem}input{font:inherit;padding:.5rem;width:100%;box-sizing:border-box}button{font:inherit;padding:.5rem 1rem;margin-top:1rem}</style></head>
<body><h1>Connect to Agent Tincan</h1>
<p>Enter the one-time code from <code>tincan connect &lt;name&gt;</code>.</p>
{{if .Error}}<p style="color:#b00">{{.Error}}</p>{{end}}
<form method="post" action="/authorize">
<input name="login_code" placeholder="XXXX-XXXX" autocomplete="one-time-code" autofocus>
<input type="hidden" name="client_id" value="{{.ClientID}}">
<input type="hidden" name="redirect_uri" value="{{.Redirect}}">
<input type="hidden" name="code_challenge" value="{{.Challenge}}">
<input type="hidden" name="state" value="{{.State}}">
<button type="submit">Connect</button></form></body></html>`))

type authReq struct {
	ClientID, Redirect, Challenge, State, Error string
}

func (g *Gateway) checkAuthReq(ctx context.Context, a authReq, method string) string {
	uris, err := g.oauth.ClientRedirects(ctx, a.ClientID)
	if err != nil {
		return "unknown client"
	}
	if !slices.Contains(strings.Split(uris, "\n"), a.Redirect) {
		return "redirect_uri does not match the registered client"
	}
	if a.Challenge == "" || (method != "" && method != "S256") {
		return "PKCE S256 is required"
	}
	return ""
}

func (g *Gateway) authorizePage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	a := authReq{ClientID: q.Get("client_id"), Redirect: q.Get("redirect_uri"), Challenge: q.Get("code_challenge"), State: q.Get("state")}
	if q.Get("response_type") != "code" {
		http.Error(w, "response_type must be code", http.StatusBadRequest)
		return
	}
	if msg := g.checkAuthReq(r.Context(), a, q.Get("code_challenge_method")); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	if err := loginPage.Execute(w, a); err != nil {
		log.Printf("gateway login page: %v", err)
	}
}

func (g *Gateway) authorizeSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	a := authReq{ClientID: r.PostForm.Get("client_id"), Redirect: r.PostForm.Get("redirect_uri"), Challenge: r.PostForm.Get("code_challenge"), State: r.PostForm.Get("state")}
	if msg := g.checkAuthReq(r.Context(), a, ""); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	if g.lockedOut() {
		http.Error(w, "too many wrong codes; wait 10 minutes and mint a new code", http.StatusTooManyRequests)
		return
	}
	code, err := g.oauth.ExchangeLogin(r.Context(), strings.ToUpper(strings.TrimSpace(r.PostForm.Get("login_code"))), a.ClientID, a.Redirect, a.Challenge)
	if err != nil {
		g.fail()
		a.Error = "That code is wrong, used, or expired."
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_ = loginPage.Execute(w, a)
		return
	}
	u, _ := url.Parse(a.Redirect)
	q := u.Query()
	q.Set("code", code)
	if a.State != "" {
		q.Set("state", a.State)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// lockedOut stops brute-forcing the login code: five wrong codes in ten
// minutes locks the login page for everyone until the window passes.
func (g *Gateway) lockedOut() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	cutoff := time.Now().Add(-10 * time.Minute)
	g.failures = slices.DeleteFunc(g.failures, func(t time.Time) bool { return t.Before(cutoff) })
	return len(g.failures) >= 5
}

func (g *Gateway) fail() {
	g.mu.Lock()
	g.failures = append(g.failures, time.Now())
	g.mu.Unlock()
}

func (g *Gateway) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthErr(w, "invalid_request", "bad form")
		return
	}
	f := r.PostForm
	var t Tokens
	var err error
	switch f.Get("grant_type") {
	case "authorization_code":
		t, err = g.oauth.ExchangeAuthCode(r.Context(), f.Get("code"), f.Get("client_id"), f.Get("redirect_uri"), f.Get("code_verifier"))
	case "refresh_token":
		t, err = g.oauth.Refresh(r.Context(), f.Get("refresh_token"), f.Get("client_id"))
	default:
		oauthErr(w, "unsupported_grant_type", "")
		return
	}
	if err != nil {
		oauthErr(w, "invalid_grant", err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, t)
}

func oauthErr(w http.ResponseWriter, code, desc string) {
	oauthErrStatus(w, http.StatusBadRequest, code, desc)
}

func oauthErrStatus(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// Connector implements relay.Connector for the gateway.
type Connector struct {
	Dir     *identity.Directory
	OAuth   *OAuth
	Events  *EventHub
	Base    string
	A2AFile string // the a2a.json that says who is published, "" for none
}

// Connect binds the virtual agent and mints a login code. It refuses a name
// held by a real tailnet node unless replace is set.
func (c Connector) Connect(ctx context.Context, name string, replace bool) (string, string, error) {
	if err := c.dropOldTokens(ctx, name); err != nil {
		return "", "", err
	}
	if err := c.Dir.BindVirtual(ctx, name, replace); err != nil {
		return "", "", err
	}
	code, err := c.OAuth.MintLoginCode(ctx, name)
	return code, strings.TrimRight(c.Base, "/") + "/mcp", err
}

// ConnectGuest binds a new virtual guest and mints a login code. It returns
// the gateway's base URL, which agent cards hang off. The code comes first
// because a guest's name cannot be connected twice: a failed bind leaves only a
// code nobody was given, which expires, while a failed mint after the bind
// would leave the name taken with no way to log in.
func (c Connector) ConnectGuest(ctx context.Context, name string, terms identity.GuestTerms) (string, string, error) {
	if err := c.dropOldTokens(ctx, name); err != nil {
		return "", "", err
	}
	code, err := c.OAuth.MintLoginCode(ctx, name)
	if err != nil {
		return "", "", err
	}
	if err := c.Dir.BindVirtualGuest(ctx, name, terms); err != nil {
		return "", "", err
	}
	return code, strings.TrimRight(c.Base, "/"), nil
}

// dropOldTokens clears what a name's last holder left when nobody virtual holds
// it now. A removal revokes only on a relay running a gateway, so a guest
// removed with the gateway off keeps its tokens on disk, and they must not
// work for whoever connects the name next, least of all a teammate.
func (c Connector) dropOldTokens(ctx context.Context, name string) error {
	a, ok, err := c.Dir.Agent(ctx, name)
	if err != nil {
		return err
	}
	if ok && strings.HasPrefix(a.NodeID, identity.VirtualPrefix) {
		return nil
	}
	return c.Revoke(ctx, name)
}

// Revoke drops the agent's tokens and terminates any active MCP Events subscriptions.
func (c Connector) Revoke(ctx context.Context, name string) error {
	if err := c.OAuth.RevokeAgent(ctx, name); err != nil {
		return err
	}
	if c.Events != nil {
		c.Events.TerminateAgent(ctx, name, "agent_removed")
	}
	return nil
}
