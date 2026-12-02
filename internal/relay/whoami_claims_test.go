package relay_test

import (
	"fmt"
	"testing"

	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

// GET /v1/whoami?claims=1 returns all of the caller's open claimed asks (beyond
// the 10-item X-Tincan-Held header cap), while omitting the field when ?claims=1
// is not requested.
func TestWhoAmIClaimsParam(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	ctx := t.Context()
	grok, muse := m.Client(t, "grokbot"), m.Client(t, "muse")

	const total = 12
	for i := range total {
		req, err := grok.Send(ctx, "muse", fmt.Sprintf("ask %d", i), envelope.KindAsk, "", false)
		if err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		if _, err := muse.Claim(ctx, req.ID); err != nil {
			t.Fatalf("claim %d: %v", i, err)
		}
	}

	var plain struct {
		Name   string           `json:"name"`
		Claims *[]envelope.Held `json:"claims"`
	}
	if err := muse.Raw(ctx, "GET", "/v1/whoami", nil, &plain); err != nil {
		t.Fatalf("whoami: %v", err)
	}
	if plain.Name != "muse" || plain.Claims != nil {
		t.Fatalf("plain whoami unexpectedly carried claims: %+v", plain)
	}

	var withClaims struct {
		Name            string           `json:"name"`
		Claims          *[]envelope.Held `json:"claims"`
		ClaimsTruncated bool             `json:"claims_truncated"`
	}
	if err := muse.Raw(ctx, "GET", "/v1/whoami?claims=1", nil, &withClaims); err != nil {
		t.Fatalf("whoami?claims=1: %v", err)
	}
	if withClaims.Claims == nil || len(*withClaims.Claims) != total || withClaims.ClaimsTruncated {
		t.Fatalf("whoami?claims=1 = %+v, want %d claims and truncated=false", withClaims, total)
	}
}
