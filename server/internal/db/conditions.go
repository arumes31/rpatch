package db

import "time"

// Condition is a host condition event that was seen and may have been
// notified.
type Condition struct {
	NodeID     string
	Event      string
	Name       string // the host's name when it was seen
	FirstSeen  time.Time
	NotifiedAt *time.Time
}

// ListConditions returns every stored condition.
func ListConditions() ([]Condition, error) {
	if DB == nil {
		return nil, errNoDB
	}
	rows, err := DB.Query(`SELECT node_id, event, name, first_seen, notified_at FROM node_conditions`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Condition
	for rows.Next() {
		var c Condition
		if err := rows.Scan(&c.NodeID, &c.Event, &c.Name, &c.FirstSeen, &c.NotifiedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SaveCondition inserts or updates a condition.
func SaveCondition(c Condition) error {
	if DB == nil {
		return errNoDB
	}
	_, err := DB.Exec(`INSERT INTO node_conditions (node_id, event, name, first_seen, notified_at) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (node_id, event) DO UPDATE SET name = EXCLUDED.name, notified_at = EXCLUDED.notified_at`,
		c.NodeID, c.Event, clip(c.Name, 255), c.FirstSeen, c.NotifiedAt)
	return err
}

// DeleteCondition removes a condition that ended.
func DeleteCondition(nodeID, event string) error {
	if DB == nil {
		return errNoDB
	}
	_, err := DB.Exec(`DELETE FROM node_conditions WHERE node_id = $1 AND event = $2`, nodeID, event)
	return err
}
