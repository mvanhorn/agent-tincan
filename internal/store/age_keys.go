package store

import "context"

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
// agent, or clears it when key is "". It writes only while agent is a
// teammate bound to nodeID, checked in the same statement, and reports
// whether it did. PutAgent drops the key when the agent moves.
func (s *Store) SetAgeKey(ctx context.Context, agent, nodeID, key string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE agents SET age_key = ? WHERE name = ? AND node_id = ? AND guest_until = 0`, nullable(key), agent, nodeID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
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
