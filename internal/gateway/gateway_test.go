package gateway_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/gateway"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

type env struct {
	m     *testrelay.Mesh
	gw    *httptest.Server
	oauth *gateway.OAuth
	conn  gateway.Connector
	g     *gateway.Gateway
	a2a   string // where this relay's a2a.json would go
}

func setup(t *testing.T) *env {
	t.Helper()
	return setupWith(t, relay.Config{MaxWait: 3 * time.Second})
}

func setupWith(t *testing.T, cfg relay.Config) *env {
	t.Helper()
	m := testrelay.New(t, cfg)
	oauth, err := gateway.NewOAuth(m.Store.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{m: m, oauth: oauth}
	var gwHandler http.Handler
	e.gw = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gwHandler.ServeHTTP(w, r) }))
	t.Cleanup(e.gw.Close)
	e.a2a = filepath.Join(t.TempDir(), "a2a.json")
	e.g = gateway.New(e.gw.URL, oauth, m.Server.Handler(), "test")
	e.g.SetA2AFile(e.a2a)
	gwHandler = e.g.Handler()
	e.conn = gateway.Connector{Dir: m.Dir, OAuth: oauth, Base: e.gw.URL, A2AFile: e.a2a}
	m.Server.SetConnector(e.conn)
	return e
}

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// login runs the ChatGPT-side OAuth dance and returns an access token.
func (e *env) login(t *testing.T, code string) (string, *http.Response) {
	t.Helper()
	s, resp := e.loginSession(t, code)
	return s.AccessToken, resp
}

// session is what a completed login leaves ChatGPT holding.
type session struct {
	gateway.Tokens
	ClientID string
}

// loginSession runs the OAuth dance and returns the tokens and client_id.
func (e *env) loginSession(t *testing.T, code string) (session, *http.Response) {
	t.Helper()
	const redirect = "https://chatgpt.com/connector_platform_oauth_redirect"
	reg, _ := http.Post(e.gw.URL+"/register", "application/json", strings.NewReader(`{"redirect_uris":["`+redirect+`"],"client_name":"ChatGPT"}`))
	var client struct {
		ClientID string `json:"client_id"`
	}
	json.NewDecoder(reg.Body).Decode(&client)
	reg.Body.Close()
	verifier := "a-long-random-verifier-string-for-pkce-0123456789"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	page, _ := http.Get(e.gw.URL + "/authorize?" + url.Values{"response_type": {"code"}, "client_id": {client.ClientID}, "redirect_uri": {redirect},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "state": {"xyz"}}.Encode())
	body, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if page.StatusCode != 200 || !strings.Contains(string(body), "tincan connect") {
		t.Fatalf("login page %d: %s", page.StatusCode, body)
	}
	resp, err := noRedirect.PostForm(e.gw.URL+"/authorize", url.Values{"login_code": {code}, "client_id": {client.ClientID},
		"redirect_uri": {redirect}, "code_challenge": {challenge}, "state": {"xyz"}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusFound {
		return session{}, resp
	}
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if loc.Query().Get("state") != "xyz" {
		t.Fatalf("state not echoed: %s", loc)
	}
	tok, _ := http.PostForm(e.gw.URL+"/token", url.Values{"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")},
		"client_id": {client.ClientID}, "redirect_uri": {redirect}, "code_verifier": {verifier}})
	var tokens gateway.Tokens
	json.NewDecoder(tok.Body).Decode(&tokens)
	tok.Body.Close()
	if tokens.AccessToken == "" {
		t.Fatalf("no access token (status %d)", tok.StatusCode)
	}
	return session{Tokens: tokens, ClientID: client.ClientID}, resp
}

type bearer struct{ tok string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.tok)
	return http.DefaultTransport.RoundTrip(r)
}

func (e *env) mcpSession(t *testing.T, tok string) *mcp.ClientSession {
	t.Helper()
	tr := &mcp.StreamableClientTransport{Endpoint: e.gw.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{tok}}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "chatgpt"}, nil).Connect(t.Context(), tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// AE8: ChatGPT logs in once with Matt's code, then asks Instinct something.
func TestChatGPTConnectsAndAsks(t *testing.T) {
	e := setup(t)
	code, mcpURL, err := e.conn.Connect(context.Background(), "chatgpt", false)
	if err != nil || mcpURL != e.gw.URL+"/mcp" {
		t.Fatalf("connect: %v %s", err, mcpURL)
	}
	tok, _ := e.login(t, code)
	cs := e.mcpSession(t, tok)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "ask", Arguments: map[string]any{"to": "instinct", "message": "what's in the report", "wait_seconds": 1}})
	if err != nil || res.IsError {
		t.Fatalf("ask: %v %+v", err, res)
	}
	in, err := e.m.Client(t, "instinct").Poll(context.Background(), 0)
	reqs := in.Requests
	if err != nil || len(reqs) != 1 || reqs[0].From != "chatgpt" {
		t.Fatalf("instinct got %+v, %v", reqs, err)
	}
}

func TestRemoteAttachmentUploadAboveNormalRequestLimit(t *testing.T) {
	e, _ := setupWithEvents(t)
	e.m.Server.SetAttachmentDir(t.TempDir())
	code, _, err := e.conn.Connect(t.Context(), "sender", false)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := e.login(t, code)
	cs := e.mcpSession(t, tok)
	payload := strings.Repeat("x", int(client.MaxAttachmentBytes))
	id := uploadRemoteFixture(t, cs, "large.txt", "text/plain", []byte(payload))
	read, err := cs.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "attachment://" + id})
	if err != nil || len(read.Contents) != 1 || read.Contents[0].Text != payload {
		t.Fatalf("resource content did not round-trip: %v", err)
	}
	over, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "upload_attachment", Arguments: map[string]any{
		"name": "too-large.txt", "content": base64.StdEncoding.EncodeToString([]byte(payload + "x")),
	}})
	if err != nil || !over.IsError || !strings.Contains(toolText(over), "exceeds the relay limit") {
		t.Fatalf("one byte over did not return the upload limit error: %v %s", err, toolText(over))
	}
	response, _ := postMCP(t, e.gw.URL+"/mcp", tok, nil, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "events/list",
		"params": map[string]any{"padding": strings.Repeat("x", int(client.Defaults(client.RelayAPI).MaxBodyBytes))},
	})
	if response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized MCP Events request returned HTTP %d", response.StatusCode)
	}
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	read, write time.Time
}

func (w *deadlineRecorder) SetReadDeadline(d time.Time) error {
	w.read = d
	return nil
}

func (w *deadlineRecorder) SetWriteDeadline(d time.Time) error {
	w.write = d
	return nil
}

func TestRemoteAttachmentTransferDeadline(t *testing.T) {
	e, _ := setupWithEvents(t)
	e.m.Server.SetAttachmentDir(t.TempDir())
	code, _, err := e.conn.Connect(t.Context(), "sender", false)
	if err != nil {
		t.Fatal(err)
	}
	token, _ := e.login(t, code)
	handler := e.g.Handler()
	for _, tc := range []struct {
		name                            string
		large, chunked, unauthenticated bool
	}{
		{name: "small"},
		{name: "small chunked", chunked: true},
		{name: "large", large: true},
		{name: "large chunked", large: true, chunked: true},
		{name: "unauthenticated", large: true, unauthenticated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			size := 10
			if tc.large {
				size = int(client.Defaults(client.RelayAPI).MaxBodyBytes)
			}
			body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"upload_attachment","arguments":{"name":"test.txt","content":"` +
				base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'x'}, size)) + `"}}}`
			r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			if !tc.unauthenticated {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			if tc.chunked {
				r.ContentLength = -1
			}
			w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			start := time.Now()
			handler.ServeHTTP(w, r)
			if tc.unauthenticated {
				if w.Code != http.StatusUnauthorized {
					t.Fatalf("unauthenticated upload returned HTTP %d", w.Code)
				}
			} else if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "uploaded") {
				t.Fatalf("upload returned HTTP %d: %s", w.Code, w.Body)
			}
			if tc.large && !tc.unauthenticated {
				if w.read.Before(start.Add(client.AttachmentTimeout)) || !w.write.Equal(w.read) {
					t.Fatalf("upload deadlines: read %v, write %v", w.read, w.write)
				}
			} else if !w.read.IsZero() || !w.write.IsZero() {
				t.Fatalf("request changed deadlines: read %v, write %v", w.read, w.write)
			}
		})
	}
}

func toolText(res *mcp.CallToolResult) string {
	if res == nil {
		return "<nil>"
	}
	var out strings.Builder
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			out.WriteString(text.Text)
		}
	}
	return out.String()
}

func uploadRemoteFixture(t *testing.T, cs *mcp.ClientSession, name, mime string, content []byte) string {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "upload_attachment", Arguments: map[string]any{
		"name": name, "mime": mime, "content": base64.StdEncoding.EncodeToString(content),
	}})
	if err != nil || res.IsError {
		t.Fatalf("upload_attachment: %v %s", err, toolText(res))
	}
	match := regexp.MustCompile(`(?m)^Attachment ([0-9a-f]{20}) uploaded`).FindStringSubmatch(toolText(res))
	if len(match) != 2 {
		t.Fatalf("upload did not return an attachment id: %s", toolText(res))
	}
	return match[1]
}

func TestRemoteAttachmentAskReplyAndRecipientRead(t *testing.T) {
	e := setup(t)
	e.m.Server.SetAttachmentDir(t.TempDir())
	connect := func(name string) *mcp.ClientSession {
		t.Helper()
		code, _, err := e.conn.Connect(t.Context(), name, false)
		if err != nil {
			t.Fatal(err)
		}
		token, _ := e.login(t, code)
		return e.mcpSession(t, token)
	}
	sender, recipient, outsider := connect("sender"), connect("recipient"), connect("outsider")
	const first = "remote ask fixture\n"
	firstID := uploadRemoteFixture(t, sender, "ask.txt", "text/plain", []byte(first))
	ask, err := sender.CallTool(t.Context(), &mcp.CallToolParams{Name: "ask", Arguments: map[string]any{
		"to": "recipient", "message": "read the attachment", "attach": []string{firstID}, "wait_seconds": 1,
	}})
	if err != nil || ask.IsError {
		t.Fatalf("ask with uploaded id: %v %s", err, toolText(ask))
	}
	requestID := regexp.MustCompile(`[a-f0-9]{20}`).FindString(toolText(ask))
	if requestID == "" {
		t.Fatalf("ask has no request id: %s", toolText(ask))
	}
	inbox, err := recipient.CallTool(t.Context(), &mcp.CallToolParams{Name: "check_inbox", Arguments: map[string]any{}})
	if err != nil || inbox.IsError || !strings.Contains(toolText(inbox), firstID) {
		t.Fatalf("recipient inbox: %v %s", err, toolText(inbox))
	}
	if strings.Contains(toolText(inbox), first) {
		t.Fatal("inbox expanded non-image content automatically")
	}
	read, err := recipient.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_attachment", Arguments: map[string]any{"id": firstID}})
	if err != nil || read.IsError || !strings.Contains(toolText(read), first) {
		t.Fatalf("recipient read: %v %s", err, toolText(read))
	}
	second := []byte{0, 0xff, 'b', 0, '\n'}
	secondID := uploadRemoteFixture(t, recipient, "reply.bin", "application/octet-stream", second)
	reply, err := recipient.CallTool(t.Context(), &mcp.CallToolParams{Name: "reply", Arguments: map[string]any{
		"request_id": requestID, "message": "fixture returned", "attach": []string{secondID},
	}})
	if err != nil || reply.IsError {
		t.Fatalf("reply with uploaded id: %v %s", err, toolText(reply))
	}
	got, err := sender.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_reply", Arguments: map[string]any{"request_id": requestID}})
	if err != nil || got.IsError || !strings.Contains(toolText(got), secondID) || len(got.Content) != 1 {
		t.Fatalf("reply should list the attachment without expanding it: %v %s", err, toolText(got))
	}
	returned, err := sender.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_attachment", Arguments: map[string]any{"id": secondID}})
	if err != nil || returned.IsError || len(returned.Content) != 2 {
		t.Fatalf("sender read of reply attachment: %v %s", err, toolText(returned))
	}
	uri := "attachment://" + secondID
	embedded, ok := returned.Content[1].(*mcp.EmbeddedResource)
	if !ok || embedded.Resource.URI != uri || !bytes.Equal(embedded.Resource.Blob, second) {
		t.Fatalf("reply attachment is not the expected embedded resource: %#v", returned.Content[1])
	}
	resource, err := sender.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: uri})
	if err != nil || len(resource.Contents) != 1 || !bytes.Equal(resource.Contents[0].Blob, second) {
		t.Fatalf("resources/read did not return the exact reply bytes: %#v, %v", resource, err)
	}
	denied, err := outsider.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_attachment", Arguments: map[string]any{"id": firstID}})
	if err != nil || !denied.IsError {
		t.Fatalf("unrelated reader should receive a tool error: %v %s", err, toolText(denied))
	}
	if _, err := outsider.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: uri}); err == nil {
		t.Fatal("unrelated reader could read the reply resource")
	}
	for _, tc := range []struct {
		client *mcp.ClientSession
		want   string
	}{{outsider, "403"}, {sender, "409"}} {
		res, err := tc.client.CallTool(t.Context(), &mcp.CallToolParams{Name: "ask", Arguments: map[string]any{
			"to": "recipient", "message": "must refuse attachment", "attach": []string{firstID}, "wait_seconds": 1,
		}})
		if err != nil || !res.IsError || !strings.Contains(toolText(res), tc.want) {
			t.Fatalf("attachment send should fail with relay status %s: %v %s", tc.want, err, toolText(res))
		}
	}
}

func TestMCPNeedsAToken(t *testing.T) {
	e := setup(t)
	resp, _ := http.Post(e.gw.URL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	resp.Body.Close()
	if resp.StatusCode != 401 || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "resource_metadata=") {
		t.Fatalf("status %d, WWW-Authenticate %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	req, _ := http.NewRequest("POST", e.gw.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer made-up")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("bad token: status %d", resp.StatusCode)
	}
}

func TestLoginCodeRules(t *testing.T) {
	e := setup(t)
	code, _, _ := e.conn.Connect(context.Background(), "chatgpt", false)
	if _, resp := e.login(t, "WRNG-CODE"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong code: status %d", resp.StatusCode)
	}
	e.login(t, code)
	if _, resp := e.login(t, code); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reused code: status %d", resp.StatusCode)
	}
}

func TestBruteForceLockout(t *testing.T) {
	e := setup(t)
	code, _, _ := e.conn.Connect(context.Background(), "chatgpt", false)
	for range 5 {
		e.login(t, "BAAD-CODE")
	}
	if _, resp := e.login(t, code); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("after 5 bad codes the right code should be locked out, got %d", resp.StatusCode)
	}
}

func TestRemoveRevokesAccess(t *testing.T) {
	e := setup(t)
	code, _, _ := e.conn.Connect(context.Background(), "chatgpt", false)
	tok, _ := e.login(t, code)
	e.m.Client(t, "admin").Remove(context.Background(), "chatgpt")
	req, _ := http.NewRequest("POST", e.gw.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("token still works after remove: %d", resp.StatusCode)
	}
}

// The public side serves only MCP and OAuth; the agent API is not there.
func TestAgentAPINotExposed(t *testing.T) {
	e := setup(t)
	for _, p := range []string{"/v1/poll", "/v1/send", "/v1/agents", "/v1/admin/invite", "/v1/join", "/v1/hello?nonce=0123456789abcdef"} {
		resp, _ := http.Get(e.gw.URL + p)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s reachable on the gateway: %d", p, resp.StatusCode)
		}
	}
}

func TestRedirectMustBeHTTPS(t *testing.T) {
	e := setup(t)
	resp, _ := http.Post(e.gw.URL+"/register", "application/json", strings.NewReader(`{"redirect_uris":["http://evil.example/cb"]}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("plain-http redirect accepted: %d", resp.StatusCode)
	}
}

func TestConnectEndpointIsAdminOnly(t *testing.T) {
	e := setup(t)
	var out struct{ Code, URL string }
	if err := e.m.Client(t, "admin").Raw(context.Background(), "POST", "/v1/admin/connect", map[string]string{"name": "chatgpt"}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Code == "" || out.URL != e.gw.URL+"/mcp" {
		t.Fatalf("connect = %+v", out)
	}
	if err := e.m.Client(t, "muse").Raw(context.Background(), "POST", "/v1/admin/connect", map[string]string{"name": "chatgpt"}, nil); err == nil {
		t.Fatal("muse should not be able to connect agents")
	}
}

func (e *env) refresh(t *testing.T, refreshToken, clientID string) (gateway.Tokens, int) {
	t.Helper()
	resp, err := http.PostForm(e.gw.URL+"/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}, "client_id": {clientID}})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var tokens gateway.Tokens
	json.NewDecoder(resp.Body).Decode(&tokens)
	return tokens, resp.StatusCode
}

// ChatGPT's access tokens expire hourly, so long-lived connections live on
// refresh: it must issue a working token, rotate single-use, and bind to the
// client that got it.
func TestRefreshRotatesTokens(t *testing.T) {
	e := setup(t)
	code, _, _ := e.conn.Connect(context.Background(), "chatgpt", false)
	s, _ := e.loginSession(t, code)
	if s.RefreshToken == "" || s.ClientID == "" {
		t.Fatalf("login left no refresh token or client_id: %+v", s)
	}

	fresh, status := e.refresh(t, s.RefreshToken, s.ClientID)
	if status != http.StatusOK || fresh.AccessToken == "" || fresh.RefreshToken == "" {
		t.Fatalf("refresh: status %d, %+v", status, fresh)
	}
	if fresh.AccessToken == s.AccessToken || fresh.RefreshToken == s.RefreshToken {
		t.Fatal("refresh returned the old tokens")
	}
	cs := e.mcpSession(t, fresh.AccessToken)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_agents", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("list_agents with refreshed token: %v %+v", err, res)
	}

	if tok, status := e.refresh(t, s.RefreshToken, s.ClientID); status != http.StatusBadRequest || tok.AccessToken != "" {
		t.Fatalf("reused refresh token: status %d, %+v", status, tok)
	}

	if tok, status := e.refresh(t, fresh.RefreshToken, "tincan-someone-else"); status != http.StatusBadRequest || tok.AccessToken != "" {
		t.Fatalf("refresh with mismatched client_id: status %d, %+v", status, tok)
	}
}

func register(t *testing.T, e *env, body string) (*http.Response, map[string]any) {
	t.Helper()
	resp, err := http.Post(e.gw.URL+"/register", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func TestRegisterRejectsTooManyRedirects(t *testing.T) {
	e := setup(t)
	uris := make([]string, 6)
	for i := range uris {
		uris[i] = `"https://chatgpt.com/cb` + string(rune('a'+i)) + `"`
	}
	resp, out := register(t, e, `{"redirect_uris":[`+strings.Join(uris, ",")+`]}`)
	if resp.StatusCode != http.StatusBadRequest || out["error"] == nil {
		t.Fatalf("6 redirect URIs: status %d, %v", resp.StatusCode, out)
	}
}

func TestRegisterRejectsOversizeRedirect(t *testing.T) {
	e := setup(t)
	long := "https://chatgpt.com/" + strings.Repeat("a", 2048)
	resp, out := register(t, e, `{"redirect_uris":["`+long+`"]}`)
	if resp.StatusCode != http.StatusBadRequest || out["error"] != "invalid_redirect_uri" {
		t.Fatalf("oversize redirect URI: status %d, %v", resp.StatusCode, out)
	}
}

func TestRegisterRejectsOversizeBody(t *testing.T) {
	e := setup(t)
	resp, out := register(t, e, `{"redirect_uris":["https://chatgpt.com/cb"],"client_name":"`+strings.Repeat("x", 20<<10)+`"}`)
	if resp.StatusCode != http.StatusBadRequest || out["error"] != "invalid_client_metadata" {
		t.Fatalf("20 KB body: status %d, %v", resp.StatusCode, out)
	}
}

func countRows(t *testing.T, e *env, query string, args ...any) int {
	t.Helper()
	var n int
	if err := e.m.Store.DB().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Registration is public, so abandoned clients are pruned and the table is
// capped; expired codes and tokens are swept at the same moment.
func TestRegisterPrunesStaleClients(t *testing.T) {
	e := setup(t)
	db := e.m.Store.DB()
	now := time.Now()
	old := now.Add(-25 * time.Hour).UnixMilli()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO gw_clients(client_id, redirect_uris, created_at) VALUES (?, ?, ?)`, []any{"stale", "https://x/cb", old}},
		{`INSERT INTO gw_clients(client_id, redirect_uris, created_at) VALUES (?, ?, ?)`, []any{"kept", "https://x/cb", old}},
		{`INSERT INTO gw_clients(client_id, redirect_uris, created_at) VALUES (?, ?, ?)`, []any{"recent", "https://x/cb", now.UnixMilli()}},
		{`INSERT INTO gw_tokens(hash, kind, agent, client_id, expires_at) VALUES (?, ?, ?, ?, ?)`, []any{"live", "refresh", "chatgpt", "kept", now.Add(time.Hour).UnixMilli()}},
		{`INSERT INTO gw_tokens(hash, kind, agent, client_id, expires_at) VALUES (?, ?, ?, ?, ?)`, []any{"dead", "access", "chatgpt", "recent", now.Add(-time.Minute).UnixMilli()}},
		{`INSERT INTO gw_codes(hash, kind, agent, expires_at) VALUES (?, ?, ?, ?)`, []any{"deadcode", "login", "chatgpt", now.Add(-time.Minute).UnixMilli()}},
		{`INSERT INTO gw_codes(hash, kind, agent, expires_at) VALUES (?, ?, ?, ?)`, []any{"livecode", "login", "chatgpt", now.Add(time.Minute).UnixMilli()}},
	} {
		if _, err := db.Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	if resp, out := register(t, e, `{"redirect_uris":["https://chatgpt.com/cb"]}`); resp.StatusCode != http.StatusCreated {
		t.Fatalf("register: %d %v", resp.StatusCode, out)
	}
	for id, want := range map[string]int{"stale": 0, "kept": 1, "recent": 1} {
		if got := countRows(t, e, `SELECT count(*) FROM gw_clients WHERE client_id = ?`, id); got != want {
			t.Errorf("client %s: %d rows, want %d", id, got, want)
		}
	}
	if got := countRows(t, e, `SELECT count(*) FROM gw_tokens WHERE hash = 'dead'`); got != 0 {
		t.Error("expired token not swept")
	}
	if got := countRows(t, e, `SELECT count(*) FROM gw_tokens WHERE hash = 'live'`); got != 1 {
		t.Error("live token swept")
	}
	if got := countRows(t, e, `SELECT count(*) FROM gw_codes WHERE hash = 'deadcode'`); got != 0 {
		t.Error("expired code not swept")
	}
	if got := countRows(t, e, `SELECT count(*) FROM gw_codes WHERE hash = 'livecode'`); got != 1 {
		t.Error("live code swept")
	}
}

func TestRegisterCapsClientCount(t *testing.T) {
	e := setup(t)
	tx, err := e.m.Store.DB().Begin()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for i := range 1000 {
		if _, err := tx.Exec(`INSERT INTO gw_clients(client_id, redirect_uris, created_at) VALUES (?, ?, ?)`, "c"+strconv.Itoa(i), "https://x/cb", now); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	resp, out := register(t, e, `{"redirect_uris":["https://chatgpt.com/cb"]}`)
	if resp.StatusCode != http.StatusTooManyRequests || out["error"] == nil {
		t.Fatalf("register at the cap: status %d, %v", resp.StatusCode, out)
	}
	if got := countRows(t, e, `SELECT count(*) FROM gw_clients`); got != 1000 {
		t.Fatalf("clients = %d, want 1000", got)
	}
}

// The login page serves any agent tincan connect names, so it names the
// command without naming a product.
func TestLoginPageNamesNoProduct(t *testing.T) {
	e := setup(t)
	_, reg := register(t, e, `{"redirect_uris":["https://app.example/cb"],"client_name":"Sesame"}`)
	clientID, _ := reg["client_id"].(string)
	page, err := http.Get(e.gw.URL + "/authorize?" + url.Values{"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {"https://app.example/cb"},
		"code_challenge": {"abc"}, "code_challenge_method": {"S256"}, "state": {"xyz"}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if page.StatusCode != 200 || !strings.Contains(string(body), "tincan connect &lt;name&gt;") {
		t.Fatalf("login page %d: %s", page.StatusCode, body)
	}
	for _, bad := range []string{"chatgpt", "ChatGPT", "Sesame", "sesame"} {
		if strings.Contains(string(body), bad) {
			t.Errorf("login page names %q:\n%s", bad, body)
		}
	}
}

// AE3: chatgpt and sesame connected at once each hold their own tokens.
// Either refreshing leaves the other's session working, each call is
// attributed to its own agent, and removing one revokes only its tokens.
func TestTwoGatewayAgentsKeepSeparateTokens(t *testing.T) {
	e := setup(t)
	gptCode, _, err := e.conn.Connect(context.Background(), "chatgpt", false)
	if err != nil {
		t.Fatal(err)
	}
	sesCode, _, err := e.conn.Connect(context.Background(), "sesame", false)
	if err != nil {
		t.Fatal(err)
	}
	gpt, _ := e.loginSession(t, gptCode)
	ses, _ := e.loginSession(t, sesCode)

	sesFresh, status := e.refresh(t, ses.RefreshToken, ses.ClientID)
	if status != http.StatusOK || sesFresh.AccessToken == "" {
		t.Fatalf("sesame refresh: status %d", status)
	}
	// chatgpt's first access token still works after sesame refreshed.
	if res, err := e.mcpSession(t, gpt.AccessToken).CallTool(t.Context(), &mcp.CallToolParams{Name: "list_agents", Arguments: map[string]any{}}); err != nil || res.IsError {
		t.Fatalf("chatgpt after sesame's refresh: %v %+v", err, res)
	}
	gptFresh, status := e.refresh(t, gpt.RefreshToken, gpt.ClientID)
	if status != http.StatusOK || gptFresh.AccessToken == "" {
		t.Fatalf("chatgpt refresh after sesame's: status %d", status)
	}
	if _, status := e.refresh(t, sesFresh.RefreshToken, gpt.ClientID); status != http.StatusBadRequest {
		t.Fatalf("sesame's refresh token accepted for chatgpt's client: status %d", status)
	}

	for _, agent := range []string{"chatgpt", "sesame"} {
		tok := map[string]string{"chatgpt": gptFresh.AccessToken, "sesame": sesFresh.AccessToken}[agent]
		res, err := e.mcpSession(t, tok).CallTool(t.Context(), &mcp.CallToolParams{Name: "ask", Arguments: map[string]any{"to": "instinct", "message": "from " + agent, "wait_seconds": 1}})
		if err != nil || res.IsError {
			t.Fatalf("%s ask: %v %+v", agent, err, res)
		}
		in, err := e.m.Client(t, "instinct").Poll(context.Background(), 0)
		if err != nil || len(in.Requests) != 1 || in.Requests[0].From != agent || in.Requests[0].Body != "from "+agent {
			t.Fatalf("instinct got %+v, %v, want one request from %s", in.Requests, err, agent)
		}
	}

	if err := e.m.Client(t, "admin").Remove(context.Background(), "sesame"); err != nil {
		t.Fatal(err)
	}
	if _, status := e.refresh(t, sesFresh.RefreshToken, ses.ClientID); status != http.StatusBadRequest {
		t.Fatalf("sesame refresh after remove: status %d", status)
	}
	if res, err := e.mcpSession(t, gptFresh.AccessToken).CallTool(t.Context(), &mcp.CallToolParams{Name: "list_agents", Arguments: map[string]any{}}); err != nil || res.IsError {
		t.Fatalf("chatgpt after removing sesame: %v %+v", err, res)
	}
}

// A gateway agent uses the room tools only for rooms it is a member of.
func TestGatewayRoomTools(t *testing.T) {
	e := setup(t)
	code, _, err := e.conn.Connect(context.Background(), "chatgpt", false)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := e.login(t, code)
	cs := e.mcpSession(t, tok)
	admin := e.m.Client(t, "admin")
	for _, room := range []string{"launch", "private"} {
		if _, err := client.CreateRoom(t.Context(), admin, room); err != nil {
			t.Fatal(err)
		}
	}
	res, err := client.AddRoomMember(t.Context(), admin, "launch", "chatgpt")
	if err != nil || !strings.Contains(res.Warning, "vendor") {
		t.Fatalf("add chatgpt = %+v %v", res, err)
	}
	callText := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		r, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var b strings.Builder
		for _, c := range r.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				b.WriteString(tc.Text)
			}
		}
		return b.String(), r.IsError
	}
	if out, isErr := callText("list_rooms", nil); isErr || !strings.Contains(out, "launch") || strings.Contains(out, "private") {
		t.Fatalf("list_rooms = %q", out)
	}
	if out, isErr := callText("room_post", map[string]any{"room": "launch", "message": "hello from chatgpt"}); isErr || !strings.Contains(out, "Posted #1") {
		t.Fatalf("room_post = %q", out)
	}
	if _, isErr := callText("room_read", map[string]any{"room": "private"}); !isErr {
		t.Fatal("read a room chatgpt is not in")
	}
	if _, isErr := callText("room_post", map[string]any{"room": "private", "message": "hi"}); !isErr {
		t.Fatal("posted to a room chatgpt is not in")
	}
	// A lease over the gateway is held by the token's agent.
	if out, isErr := callText("lease", map[string]any{"action": "acquire", "resource": "launch/copy"}); isErr || !strings.Contains(out, "Leased") {
		t.Fatalf("lease = %q", out)
	}
	if out, isErr := callText("list_leases", nil); isErr || !strings.Contains(out, "chatgpt") {
		t.Fatalf("list_leases = %q", out)
	}
	// A task filed over the gateway is filed by the token's agent.
	if out, isErr := callText("add_task", map[string]any{"title": "check the launch copy"}); isErr || !strings.Contains(out, "Added task #1, now open.") {
		t.Fatalf("add_task = %q", out)
	}
	if out, isErr := callText("list_tasks", nil); isErr || !strings.Contains(out, "check the launch copy (filed by chatgpt)") {
		t.Fatalf("list_tasks = %q", out)
	}
}
