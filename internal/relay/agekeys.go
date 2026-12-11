package relay

// age public keys. An agent's machine reports its post-quantum age public
// key so the owner can encrypt secrets to a list of agents or a room's
// members (tincan secret encrypt). The relay keeps the key bound to
// the node that reported it, as WhoIs saw it, and shows it only to admins.
// A public key is not a secret: it lets someone encrypt to that machine,
// never decrypt.

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/store"
)

// handleAgeKey records the caller's age public key (PUT
// /v1/agents/self/age-key, {"key": "age1pq1..."}). Clients send it when they
// join and about daily after that, so only a new key is audited. Guests and
// virtual agents have no machine of the owner's, so they are refused.
func (s *Server) handleAgeKey(w http.ResponseWriter, r *http.Request) {
	name := s.agent(w, r)
	if name == "" {
		return
	}
	// The node is the one this call came from, read with the caller's name
	// and before the body, which a slow caller can drag out.
	c, err := s.joinCaller(r)
	if err != nil {
		writeErr(w, agentErrStatus(err), err)
		return
	}
	nodeID := c.Node.ID
	if strings.HasPrefix(nodeID, identity.VirtualPrefix) {
		writeErr(w, http.StatusForbidden, errors.New("a gateway agent has no machine of its own to hold a key"))
		return
	}
	var in struct {
		Key string `json:"key"`
	}
	if err := decodeOne(r.Body, &in, "key object"); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := client.CheckAgeKey(in.Key); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	changed, err := s.store.SetAgeKey(r.Context(), name, nodeID, in.Key)
	if errors.Is(err, identity.ErrNotJoined) {
		writeErr(w, http.StatusForbidden, fmt.Errorf("%s is not a teammate on this machine: %w", name, err))
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if changed {
		s.record(r.Context(), "age-key", "", "", name, "")
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminAgeKeys lists the age public keys of the agents named, or of a
// room's members, and why any of them is left out (GET
// /v1/admin/age-keys?agents=a,b or ?room=name, admin only).
func (s *Server) handleAdminAgeKeys(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(r) {
		writeErr(w, http.StatusForbidden, identity.ErrNotAdmin)
		return
	}
	room := r.URL.Query().Get("room")
	var names []string
	if v := r.URL.Query().Get("agents"); v != "" {
		names = strings.Split(v, ",")
	}
	if (room == "") == (len(names) == 0) {
		writeErr(w, http.StatusBadRequest, errors.New("name agents or a room, not both"))
		return
	}
	team, err := s.store.AgeKeys(r.Context(), room)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, store.ErrNoRoom) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err)
		return
	}
	out := client.AgeKeyList{Keys: []client.AgeKey{}}
	byName := map[string]store.AgentAgeKey{}
	for _, k := range team {
		byName[k.Agent] = k
		if room != "" {
			names = append(names, k.Agent)
		}
	}
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		k, ok := byName[name]
		// A member that rooms now shut out (see roomRefusal) gets no secrets.
		var refusal error
		if room != "" && !k.Guest {
			refusal = s.roomRefusal(identity.Agent{Name: name, Kind: k.Kind})
		}
		switch {
		case !ok:
			out.Unknown = append(out.Unknown, name)
		case k.Guest:
			out.Missing = append(out.Missing, client.AgeKeyMissing{Agent: name, Why: "is a guest"})
		case refusal != nil:
			out.Missing = append(out.Missing, client.AgeKeyMissing{Agent: name, Why: "is not allowed in rooms: " + refusal.Error()})
		case strings.HasPrefix(k.NodeID, identity.VirtualPrefix):
			out.Missing = append(out.Missing, client.AgeKeyMissing{Agent: name, Why: "has no machine of its own"})
		case k.Key == "":
			out.Missing = append(out.Missing, client.AgeKeyMissing{Agent: name, Why: "has no key yet (run tincan doctor on its machine)"})
		default:
			out.Keys = append(out.Keys, client.AgeKey{Agent: name, Node: k.Node, Key: k.Key})
		}
	}
	writeJSON(w, http.StatusOK, out)
}
