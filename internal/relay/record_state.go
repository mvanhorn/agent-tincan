//go:build tincan_record

package relay

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mvanhorn/agent-tincan/internal/wake"
)

// copiedFiles are the files of the state directory a recording keeps. No
// other file is opened, so the Tailscale node keys never are.
var copiedFiles = []string{"relay.db", "relay.db-wal", "invite-pepper", EmailTagKeyFile, PushKeyFile, "relay.key", "wake.json", "approval.json", FailoverFile, "a2a.json"}

// stateFiles lists what of the state in dir is copied, by path in dir, and
// its size.
func stateFiles(dir string) ([]string, int64, error) {
	var files []string
	var size int64
	add := func(name string) error {
		fi, err := os.Lstat(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", name)
		}
		files, size = append(files, name), size+fi.Size()
		return nil
	}
	for _, name := range copiedFiles {
		if err := add(name); err != nil {
			return nil, 0, err
		}
	}
	blobs, err := os.ReadDir(filepath.Join(dir, "attachments"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, 0, err
	}
	for _, e := range blobs {
		if attachmentID.MatchString(e.Name()) {
			if err := add(filepath.Join("attachments", e.Name())); err != nil {
				return nil, 0, err
			}
		}
	}
	return files, size, nil
}

// copyState copies files from the state in src to the new directory dst and
// replaces the secrets a replay does not need.
func (r *Recording) copyState(src, dst string, files []string) error {
	if err := os.Mkdir(dst, 0o700); err != nil {
		return err
	}
	for _, name := range files {
		if err := copyFile(filepath.Join(src, name), filepath.Join(dst, name)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	pepper, err := os.ReadFile(filepath.Join(dst, "invite-pepper"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	r.secrets.pepper = pepper
	if err := r.scrubWake(filepath.Join(dst, "wake.json")); err != nil {
		return fmt.Errorf("wake.json: %w", err)
	}
	if err := r.scrubDB(filepath.Join(dst, "relay.db")); err != nil {
		return fmt.Errorf("relay.db: %w", err)
	}
	return nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, in)
	if err == nil && n != fi.Size() {
		err = fmt.Errorf("copied %d of %d bytes", n, fi.Size())
	}
	return errors.Join(err, out.Close())
}

// scrubWake replaces the addresses and keys in the copied wake settings.
func (r *Recording) scrubWake(path string) error {
	cfg, err := wake.LoadConfig(path)
	if err != nil || len(cfg) == 0 {
		return err
	}
	b := r.secrets
	scrub := func(t *wake.Target) {
		if t.URL != "" {
			t.URL = b.standIn(kindURL, t.URL)
		}
		t.BearerToken = b.standIn(kindBearer, t.BearerToken)
		t.HMACSecret = b.standIn(kindHMAC, t.HMACSecret)
		t.SigningSecret = b.standIn(kindSigning, t.SigningSecret)
		t.AgentMailKey = b.standIn(kindMailKey, t.AgentMailKey)
	}
	for name, t := range cfg {
		scrub(&t)
		for i := range t.Fallback {
			scrub(&t.Fallback[i])
		}
		cfg[name] = t
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

// secretColumns are the columns of relay.db that hold a secret in the clear.
var secretColumns = []struct{ table, column, kind string }{
	{"gw_event_subscriptions", "callback_url", kindURL},
	{"gw_event_subscriptions", "signing_secret", kindSigning},
	{"gw_codes", "challenge", kindPKCE},
	{"push_subscriptions", "endpoint", kindPushEndpoint},
	{"push_subscriptions", "p256dh", kindPushKey},
	{"push_subscriptions", "auth", kindPushAuth},
	{"join_requests", "node_key", kindNodeKey},
}

// scrubDB folds the write-ahead log into the copied database, checks that
// the result is whole, and replaces the secrets in it.
func (r *Recording) scrubDB(path string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	ctx := context.Background()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var state string
	if err := db.QueryRowContext(ctx, `PRAGMA quick_check(1)`).Scan(&state); err != nil {
		return err
	}
	if state != "ok" {
		return fmt.Errorf("the copy is damaged: %s", state)
	}
	// Overwrite what is replaced, instead of leaving it in free space.
	if _, err := db.ExecContext(ctx, `PRAGMA secure_delete = ON`); err != nil {
		return err
	}
	for _, c := range secretColumns {
		if err := r.scrubColumn(ctx, db, c.table, c.column, func(s string) string { return r.secrets.standIn(c.kind, s) }); err != nil {
			return err
		}
	}
	// A failed delivery's error can name the callback's address.
	if err := r.scrubColumn(ctx, db, "gw_event_subscriptions", "last_error", r.secrets.scrub); err != nil {
		return err
	}
	for table, column := range map[string]string{"gw_tokens": "hash", "gw_codes": "hash", "invites": "code"} {
		hashes, err := column1(ctx, db, table, column)
		if err != nil {
			return err
		}
		for _, h := range hashes {
			r.secrets.stored[h] = true
		}
	}
	// Leaving write-ahead mode empties and removes the log.
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode = DELETE`).Scan(&state); err != nil {
		return err
	}
	if state != "delete" {
		return fmt.Errorf("the write-ahead log is still in use (%s)", state)
	}
	return db.Close()
}

// column1 lists the distinct non-empty values of a column, or nothing when
// an older relay's database does not have it.
func column1(ctx context.Context, db *sql.DB, table, column string) ([]string, error) {
	var has bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name = ?)`, table, column).Scan(&has); err != nil || !has {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT `+column+` FROM `+table+` WHERE `+column+` != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (r *Recording) scrubColumn(ctx context.Context, db *sql.DB, table, column string, with func(string) string) error {
	vals, err := column1(ctx, db, table, column)
	if err != nil {
		return err
	}
	for _, v := range vals {
		if to := with(v); to != v {
			if _, err := db.ExecContext(ctx, `UPDATE `+table+` SET `+column+` = ? WHERE `+column+` = ?`, to, v); err != nil {
				return err
			}
		}
	}
	return nil
}

// inviteHash is how the state holds an invite code (identity.Directory).
func inviteHash(pepper []byte, code string) string {
	mac := hmac.New(sha256.New, pepper)
	mac.Write([]byte(code))
	return hex.EncodeToString(mac.Sum(nil))
}

// longestFirst is a replacer that prefers the longest match at any place.
func longestFirst(pairs []string) *strings.Replacer {
	type pair struct{ from, to string }
	ps := make([]pair, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		ps = append(ps, pair{pairs[i], pairs[i+1]})
	}
	slices.SortStableFunc(ps, func(a, b pair) int { return cmp.Compare(len(b.from), len(a.from)) })
	args := make([]string, 0, len(pairs))
	for _, p := range ps {
		args = append(args, p.from, p.to)
	}
	return strings.NewReplacer(args...)
}
