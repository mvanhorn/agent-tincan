package store

import (
	"context"
	"strings"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/envelope"
)

// MaxUnseenReplies bounds how many unseen replies one call returns.
const MaxUnseenReplies = 50

// replyStatuses are the states that carry a reply the asker can see,
// including an interim clarification question.
var replyStatuses = []any{string(envelope.StatusAnswered), string(envelope.StatusFailed), string(envelope.StatusDeclined), string(envelope.StatusNeedsInput)}

const replyStatusIn = `status IN (?, ?, ?, ?)`

// migrateReplySeen adds reply_seen_at to a requests table created before
// replies were tracked as seen by the asker. Replies already stored are
// marked seen at their last update, so an upgrade does not hand every asker
// its whole history as new. It is a no-op on a current table.
func (s *Store) migrateReplySeen() error {
	var has bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('requests') WHERE name = 'reply_seen_at')`).Scan(&has); err != nil {
		return err
	}
	if !has {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.Exec(`ALTER TABLE requests ADD COLUMN reply_seen_at INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE requests SET reply_seen_at = updated_at WHERE `+replyStatusIn, replyStatuses...); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	_, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS requests_from_seen ON requests(from_agent, reply_seen_at)`)
	return err
}

// ParentPreviewChars bounds the parent body an unseen reply carries; the
// client shows a shorter preview still.
const ParentPreviewChars = 1000

// UnseenReplies returns up to MaxUnseenReplies of agent's own requests that
// have a reply agent has not seen yet, oldest reply first. A request asked
// while agent was handling a request addressed to it carries that parent's
// id, sender, body preview, and current status.
func (s *Store) UnseenReplies(ctx context.Context, agent string) ([]envelope.Result, error) {
	return s.UnseenRepliesFor(ctx, agent, ReplyScope{})
}

// ReplyScope is which of an agent's unseen replies one session sees.
type ReplyScope struct {
	// Session is the session asking; "" sees every reply, as before
	// sessions existed.
	Session string
	// Live lists the agent's other sessions that are still calling the
	// relay. Replies to their requests stay theirs. A reply to a session
	// not in Live (its window closed, or its MCP server restarted under a
	// new id) is open to any session, so it is never stranded.
	Live []string
	// AllLive keeps every other session's replies to that session, for a
	// relay too newly started to know which sessions are gone.
	AllLive bool
}

// sessionFilter narrows a query on requests q to the replies scope sees:
// replies to its own requests, to requests sent with no session, and to
// requests from sessions that are no longer live.
func sessionFilter(q string, scope ReplyScope) (string, []any) {
	if scope.Session == "" {
		return "", nil
	}
	if scope.AllLive {
		return ` AND ` + q + `from_session IN (?, '')`, []any{scope.Session}
	}
	var live []any
	for _, l := range scope.Live {
		if l != "" && l != scope.Session {
			live = append(live, l)
		}
	}
	if len(live) == 0 {
		return "", nil
	}
	return ` AND ` + q + `from_session NOT IN (?` + strings.Repeat(", ?", len(live)-1) + `)`, live
}

// UnseenRepliesFor is UnseenReplies as scope sees them: replies to
// requests from other live sessions are left out.
func (s *Store) UnseenRepliesFor(ctx context.Context, agent string, scope ReplyScope) ([]envelope.Result, error) {
	return s.UnseenReplyPage(ctx, agent, scope, 0)
}

func (s *Store) UnseenReplyPage(ctx context.Context, agent string, scope ReplyScope, offset int) ([]envelope.Result, error) {
	where, sargs := sessionFilter("q.", scope)
	args := append([]any{ParentPreviewChars, agent}, replyStatuses...)
	args = append(append(args, sargs...), MaxUnseenReplies, offset)
	rows, err := s.db.QueryContext(ctx, `SELECT `+prefixed("q.", requestCols)+`, p.from_agent, p.status, p.body, p.created_at, p.attachments, q.reply_generation,
		COALESCE(par.id, ''), COALESCE(par.from_agent, ''), CASE WHEN par.was_held = 1 AND par.approved = 0 AND par.from_agent != q.from_agent THEN 'waiting for the owner''s approval' ELSE COALESCE(substr(par.body, 1, ?), '') END, COALESCE(par.status, ''), COALESCE(par.room_post_id, 0)
		FROM requests q JOIN replies p ON p.request_id = q.id
		LEFT JOIN requests par ON q.parent_id != '' AND par.id = q.parent_id AND par.to_agent = q.from_agent
		WHERE q.from_agent = ? AND q.reply_seen_at = 0 AND q.`+replyStatusIn+where+`
		ORDER BY p.created_at, q.id LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []envelope.Result
	for rows.Next() {
		var rep envelope.Reply
		var repStatus string
		var repCreated int64
		var par envelope.Parent
		var parStatus, repAtts string
		req, st, err := scanRequest(extraCols{rows, []any{&rep.From, &repStatus, &rep.Body, &repCreated, &repAtts, &rep.Generation, &par.ID, &par.From, &par.Body, &parStatus, &par.RoomPostID}})
		if err != nil {
			return nil, err
		}
		if rep.Attachments, err = decodeAttachments(repAtts); err != nil {
			return nil, err
		}
		rep.RequestID, rep.Status, rep.CreatedAt = req.ID, envelope.Status(repStatus), time.UnixMilli(repCreated).UTC()
		res := envelope.Result{Request: req, Status: st, Reply: &rep, Exchanges: req.Exchanges}
		if par.ID != "" {
			par.Status = envelope.Status(parStatus)
			res.Parent = &par
		}
		out = append(out, res)
	}
	return out, rows.Err()
}

// CountUnseenReplies returns how many replies to agent's requests it has not
// seen, without the MaxUnseenReplies bound.
func (s *Store) CountUnseenReplies(ctx context.Context, agent string) (int, error) {
	return s.CountUnseenRepliesFor(ctx, agent, ReplyScope{})
}

// CountUnseenRepliesFor is CountUnseenReplies as scope sees them, counting
// what UnseenRepliesFor would return.
func (s *Store) CountUnseenRepliesFor(ctx context.Context, agent string, scope ReplyScope) (int, error) {
	var n int
	where, sargs := sessionFilter("", scope)
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM requests WHERE from_agent = ? AND reply_seen_at = 0 AND `+replyStatusIn+where,
		append(append([]any{agent}, replyStatuses...), sargs...)...).Scan(&n)
	return n, err
}

// UnseenReplyIDs lists the ids of agent's own requests whose replies it has
// not seen, oldest request first: the replies CountUnseenReplies counts.
func (s *Store) UnseenReplyIDs(ctx context.Context, agent string) ([]string, error) {
	return s.ids(ctx, `SELECT id FROM requests WHERE from_agent = ? AND reply_seen_at = 0 AND `+replyStatusIn+` ORDER BY created_at, rowid`,
		append([]any{agent}, replyStatuses...)...)
}

// AgentsWithUnseenReplies returns every agent that has at least one unseen
// reply to its own requests, in name order. A restarted relay uses it to
// reschedule the reply wakes its old process held only in memory.
func (s *Store) AgentsWithUnseenReplies(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT from_agent FROM requests WHERE reply_seen_at = 0 AND `+replyStatusIn+` ORDER BY from_agent`, replyStatuses...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// MarkRepliesSeen records that agent has seen the replies to the requests in
// ids, or to the matching generations in acks. Ids agent did not send,
// or that have no reply yet, are left alone.
func (s *Store) MarkRepliesSeen(ctx context.Context, agent string, ids []string, acks ...envelope.ReplyAck) error {
	for _, ack := range acks {
		_, err := s.db.ExecContext(ctx, `UPDATE requests SET reply_seen_at = ? WHERE from_agent = ? AND id = ? AND reply_generation = ? AND reply_seen_at = 0 AND `+replyStatusIn, append([]any{s.now().UnixMilli(), agent, ack.ID, ack.Generation}, replyStatuses...)...)
		if err != nil {
			return err
		}
	}
	if len(ids) == 0 {
		return nil
	}
	args := []any{s.now().UnixMilli(), agent}
	args = append(args, replyStatuses...)
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE requests SET reply_seen_at = ?
		WHERE from_agent = ? AND reply_seen_at = 0 AND `+replyStatusIn+` AND id IN (?`+strings.Repeat(", ?", len(ids)-1)+`)`, args...)
	return err
}

// prefixed qualifies each column in a comma-separated list with p.
func prefixed(p, cols string) string {
	parts := strings.Split(cols, ", ")
	for i, c := range parts {
		parts[i] = p + c
	}
	return strings.Join(parts, ", ")
}

// extraCols scans a request row that carries more columns after
// requestCols, so scanRequest still decodes the request part.
type extraCols struct {
	sc    scanner
	extra []any
}

func (e extraCols) Scan(dest ...any) error { return e.sc.Scan(append(dest, e.extra...)...) }
