package store

import (
	"context"

	"github.com/mvanhorn/agent-tincan/internal/identity"
)

// migrateAgeKeys adds the age_key column (the age public key the agent's
// machine reported, NULL until it does) to the agents table. It is a no-op
// on a current table.
func (s *Store) migrateAgeKeys() error {
	var has bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('agents') WHERE name = 'age_key')`).Scan(&has); err != nil {
		return err
	}
	if has {
		return nil
	}
	_, err := s.db.Exec(`ALTER TABLE agents ADD COLUMN age_key TEXT`)
	return err
}

// SetAgeKey records the age public key the machine nodeID reported for
// agent, and reports whether it is a new one. It writes only while agent is
// a teammate bound to nodeID, and otherwise returns identity.ErrNotJoined.
// PutAgent drops the key when the agent moves.
func (s *Store) SetAgeKey(ctx context.Context, agent, nodeID, key string) (bool, error) {
	const bound = `name = ? AND node_id = ? AND guest_until = 0`
	res, err := s.db.ExecContext(ctx, `UPDATE agents SET age_key = ? WHERE `+bound+` AND age_key IS NOT ?`, key, agent, nodeID, key)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return n > 0, err
	}
	var ok bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agents WHERE `+bound+`)`, agent, nodeID).Scan(&ok); err != nil {
		return false, err
	}
	if !ok {
		return false, identity.ErrNotJoined
	}
	return false, nil
}

// AgentAgeKey is an agent, its machine and kind, and the key that machine reported,
// "" when it has reported none.
type AgentAgeKey struct {
	Agent, NodeID, Node, Kind, Key string
	Guest                          bool
}

// AgeKeys lists the agents by name with their keys: all of them, or the
// members of room when it is set. An unknown room is ErrNoRoom.
func (s *Store) AgeKeys(ctx context.Context, room string) ([]AgentAgeKey, error) {
	query := `SELECT name, node_id, node_name, COALESCE(kind, ''), guest_until != 0, COALESCE(age_key, '') FROM agents`
	var args []any
	if room != "" {
		id, err := roomID(ctx, s.db, room)
		if err != nil {
			return nil, err
		}
		query += ` WHERE name IN (SELECT agent FROM room_members WHERE room_id = ?)`
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentAgeKey
	for rows.Next() {
		var k AgentAgeKey
		if err := rows.Scan(&k.Agent, &k.NodeID, &k.Node, &k.Kind, &k.Guest, &k.Key); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}
