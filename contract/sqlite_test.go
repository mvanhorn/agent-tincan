package contract

import (
	"bufio"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/gateway"
	"github.com/mvanhorn/agent-tincan/internal/notes"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/store"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

// TestSQLite is the Go side of sqlite_contract.py. TINCAN_SQLITE names what
// to do and TINCAN_SQLITE_DB the database.
func TestSQLite(t *testing.T) {
	path := os.Getenv("TINCAN_SQLITE_DB")
	switch os.Getenv("TINCAN_SQLITE") {
	case "":
		t.Skip("only runs for contract/sqlite_contract.py")
	case "relay":
		makeRelayDB(t, path)
	case "turn":
		takeTurn(t, path)
	case "serve":
		serveSQLite(t, path)
	}
}

// makeRelayDB drives a relay on loopback, then saves its database at path with
// the gateway's tables added.
func makeRelayDB(t *testing.T, path string) {
	m := testrelay.New(t, relay.Config{})
	instinct := m.Client(t, "instinct")
	// The relay limits how fast one agent sends.
	senders := []*client.Relay{m.Client(t, "muse"), m.Client(t, "grokbot")}
	for i := range 40 {
		req, err := senders[i%2].Send(t.Context(), "instinct", fmt.Sprintf("relay ask %d about the café", i), envelope.KindAsk, "", false)
		if err != nil {
			t.Fatal(err)
		}
		if i%4 == 0 {
			continue
		}
		if _, err := instinct.Claim(t.Context(), req.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := instinct.Reply(t.Context(), req.ID, fmt.Sprintf("relay answer %d, naïve", i), envelope.StatusAnswered); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := gateway.NewOAuth(m.Store.DB(), time.Now); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.NewEventStore(m.Store.DB(), time.Now); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Store.DB().Exec(`VACUUM INTO ?`, path); err != nil {
		t.Fatal(err)
	}
}

// takeTurn opens path as the relay does, sends and answers one request, and
// prints what the relay's own search and checks make of the database.
func takeTurn(t *testing.T, path string) {
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, word := t.Context(), os.Getenv("TINCAN_SQLITE_WORD")
	req, err := st.Enqueue(ctx, envelope.Request{From: "muse", To: "instinct", Kind: envelope.KindAsk, Body: "go asks " + word}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Claim(ctx, req.ID, "instinct", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Reply(ctx, req.ID, "instinct", envelope.Reply{Body: "go answers " + word, Status: envelope.StatusAnswered}); err != nil {
		t.Fatal(err)
	}
	if err := st.Audit(ctx, store.AuditEvent{Event: "sent", RequestID: req.ID, TraceID: req.TraceID, Actor: "muse"}); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Integrity string
		Audited   int
		Found     []string
	}
	if err := st.DB().QueryRow(`PRAGMA integrity_check`).Scan(&out.Integrity); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`INSERT INTO requests_fts(requests_fts) VALUES ('integrity-check')`); err != nil {
		t.Fatal(err)
	}
	if out.Audited, err = st.VerifyAudit(ctx); err != nil {
		t.Fatal(err)
	}
	hits, err := st.Search(ctx, word, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		out.Found = append(out.Found, h.Snippet+" / "+h.ReplySnippet)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("turn " + string(raw))
}

// serveSQLite is blood/sqlite/driver.blood in Go, on the driver Go uses.
func serveSQLite(t *testing.T, path string) {
	// Any search registers the notes agent's own tincan_fold; this one then
	// finds no database.
	_, _ = (&notes.Bear{DB: path + ".none", TempDir: t.TempDir()}).Search(t.Context(), "x")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	fmt.Println("ok")
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		words := strings.Split(strings.TrimSuffix(line, "\n"), " ")
		out, err := runSQLite(db, words)
		if e, ok := err.(*sqlite.Error); ok {
			fmt.Printf("%serror %d %s\n", out, e.Code(), e.Error())
		} else if err != nil {
			fmt.Printf("%serror 0 %s\n", out, err)
		} else {
			fmt.Printf("%sok\n", out)
		}
	}
}

func runSQLite(db *sql.DB, words []string) (string, error) {
	var text string
	if len(words) > 1 {
		raw, err := hex.DecodeString(words[1])
		if err != nil {
			return "", err
		}
		text = string(raw)
	}
	switch words[0] {
	case "fold":
		return "", nil
	case "exec":
		_, err := db.Exec(text)
		return "", err
	case "begin", "commit", "rollback":
		_, err := db.Exec(words[0])
		return "", err
	}
	var args []any
	for _, w := range words[2:] {
		if w == "n" {
			args = append(args, nil)
			continue
		}
		var v any
		var err error
		switch w[0] {
		case 'i':
			v, err = strconv.ParseInt(w[2:], 10, 64)
		case 'r':
			v, err = strconv.ParseFloat(w[2:], 64)
		default:
			var raw []byte
			raw, err = hex.DecodeString(w[2:])
			v = raw
			if w[0] == 't' {
				v = string(raw)
			}
		}
		if err != nil {
			return "", err
		}
		args = append(args, v)
	}
	rows, err := db.Query(text, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for rows.Next() {
		vals := make([]any, len(cols))
		into := make([]any, len(cols))
		for i := range vals {
			into[i] = &vals[i]
		}
		if err := rows.Scan(into...); err != nil {
			return out.String(), err
		}
		out.WriteString("row")
		for _, v := range vals {
			switch v := v.(type) {
			case int64:
				fmt.Fprintf(&out, " i:%d", v)
			case float64:
				fmt.Fprintf(&out, " r:%v", v)
			case string:
				out.WriteString(" t:" + hex.EncodeToString([]byte(v)))
			case []byte:
				out.WriteString(" b:" + hex.EncodeToString(v))
			case nil:
				out.WriteString(" n")
			default:
				return out.String(), fmt.Errorf("unexpected %T", v)
			}
		}
		out.WriteString("\n")
	}
	return out.String(), rows.Err()
}
