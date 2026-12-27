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
// replaces the secrets a replay does not need. The settings are written
// already redacted, and the database, which cannot be, is copied last.
func (r *Recording) copyState(ctx context.Context, src, dst string, files []string) error {
	if err := os.Mkdir(dst, 0o700); err != nil {
		return err
	}
	pepper, err := os.ReadFile(filepath.Join(src, "invite-pepper"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	r.secrets.pepper = pepper
	database := func(name string) bool { return strings.HasPrefix(name, "relay.db") }
	slices.SortStableFunc(files, func(a, b string) int { return cmp.Compare(btoi(database(a)), btoi(database(b))) })
	for _, name := range files {
		if name == "wake.json" {
			err = r.copyWake(filepath.Join(src, name), filepath.Join(dst, name))
		} else {
			err = copyFile(ctx, filepath.Join(src, name), filepath.Join(dst, name))
		}
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if err := r.scrubDB(ctx, filepath.Join(dst, "relay.db")); err != nil {
		return fmt.Errorf("relay.db: %w", err)
	}
	return nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func copyFile(ctx context.Context, from, to string) error {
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
	var n int64
	for err == nil {
		if err = ctx.Err(); err == nil {
			var m int64
			m, err = io.CopyN(out, in, 1<<20)
			n += m
		}
	}
	if err == io.EOF {
		err = nil
		if n != fi.Size() {
			err = fmt.Errorf("copied %d of %d bytes", n, fi.Size())
		}
	}
	return errors.Join(err, out.Close())
}

// copyWake copies the wake settings with their addresses and keys replaced.
func (r *Recording) copyWake(from, to string) error {
	cfg, err := wake.LoadConfig(from)
	if err != nil {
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
	return os.WriteFile(to, raw, 0o600)
}

// secretColumns are the columns of relay.db that hold a secret in the clear,
// or what the recording replaces and a replay compares with it. A column can
// hold several values, one per line.
var secretColumns = []struct{ table, column, kind string }{
	{"gw_event_subscriptions", "callback_url", kindURL},
	{"gw_event_subscriptions", "signing_secret", kindSigning},
	{"gw_codes", "challenge", kindPKCE},
	{"push_subscriptions", "endpoint", kindPushEndpoint},
	{"push_subscriptions", "p256dh", kindPushKey},
	{"push_subscriptions", "auth", kindPushAuth},
	{"join_requests", "node_key", kindNodeKey},
	{"join_requests", "code", kindJoinCode},
	{"gw_clients", "redirect_uris", ruleRedirect},
	{"gw_codes", "redirect", ruleRedirect},
}

// scrubDB folds the write-ahead log into the copied database, checks that
// the result is whole, and replaces the secrets in it.
func (r *Recording) scrubDB(ctx context.Context, path string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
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
	// Before codes were stored as hashes they were stored as they are. The
	// relay deletes those when it opens the database, and so does this.
	if codes, err := column1(ctx, db, "invites", "code"); err != nil {
		return err
	} else if len(codes) > 0 {
		if _, err := db.ExecContext(ctx, `DELETE FROM invites WHERE length(code) != 64 OR code GLOB '*[^0-9a-f]*'`); err != nil {
			return err
		}
	}
	m := r.message("")
	for _, c := range secretColumns {
		if err := r.scrubColumn(ctx, db, c.table, c.column, func(s string) string {
			lines := strings.Split(s, "\n")
			for i := range lines {
				lines[i] = m.value(c.kind, lines[i])
			}
			return strings.Join(lines, "\n")
		}); err != nil {
			return err
		}
	}
	// A failed delivery's error can name the callback's address.
	if err := r.scrubColumn(ctx, db, "gw_event_subscriptions", "last_error", m.text); err != nil {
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
	if err := wipeDeleted(ctx, db); err != nil {
		return err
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

// wipeDeleted clears what deleted rows left behind: in the tables that hold
// secrets, by emptying and refilling them under the same row numbers, and in
// the file's free pages. VACUUM would do both but renumbers rows, which the
// text index refers to.
func wipeDeleted(ctx context.Context, db *sql.DB) error {
	tables := map[string]bool{"invites": true}
	for _, c := range secretColumns {
		tables[c.table] = true
	}
	for table := range tables {
		cols, err := column1(ctx, db, `pragma_table_info('`+table+`')`, "name")
		if err != nil {
			return err
		}
		if len(cols) == 0 {
			continue
		}
		list := "rowid, " + strings.Join(cols, ", ")
		for _, q := range []string{
			`CREATE TEMP TABLE kept AS SELECT rowid AS row, * FROM ` + table,
			`DELETE FROM ` + table,
			`INSERT INTO ` + table + ` (` + list + `) SELECT row, ` + strings.Join(cols, ", ") + ` FROM kept`,
			`DROP TABLE kept`,
		} {
			if _, err := db.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("%s: %w", table, err)
			}
		}
	}
	var free, page int64
	if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil {
		return err
	}
	if err := db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&page); err != nil {
		return err
	}
	if free == 0 {
		return nil
	}
	// A value as big as the free pages takes them all, and dropping it
	// overwrites them. SQLite allows a value of about a billion bytes.
	if _, err := db.ExecContext(ctx, `CREATE TABLE tincan_fill (x)`); err != nil {
		return err
	}
	for left := free * page; left > 0; left -= 500 << 20 {
		if _, err := db.ExecContext(ctx, `INSERT INTO tincan_fill VALUES (zeroblob(?))`, min(left, 500<<20)); err != nil {
			return err
		}
	}
	_, err := db.ExecContext(ctx, `DROP TABLE tincan_fill`)
	return err
}

// column1 lists the distinct non-empty values of a column, or nothing when
// an older relay's database does not have it.
func column1(ctx context.Context, db *sql.DB, table, column string) ([]string, error) {
	if !strings.HasPrefix(table, "pragma_") {
		var has bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name = ?)`, table, column).Scan(&has); err != nil || !has {
			return nil, err
		}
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

// CopyState copies the state in src to the new directory dst as a recording
// starts with it, using this recording's stand-ins. Taken after the recorded
// relay has ended, it is what a replay should end with.
func (r *Recording) CopyState(src, dst string) error {
	files, _, err := stateFiles(src)
	if err != nil {
		return err
	}
	return r.copyState(context.Background(), src, dst, files)
}
