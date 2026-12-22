package db

import (
	"database/sql"
	"regexp"
)

// SetContainerExcluded excludes a container of a node from updates, or
// includes it again. sql.ErrNoRows: unknown node.
func SetContainerExcluded(nodeID, name string, excluded bool) error {
	if DB == nil {
		return errNoDB
	}
	if !excluded {
		_, err := DB.Exec(`DELETE FROM container_exclusions WHERE node_id = $1 AND name = $2`, nodeID, name)
		return err
	}
	res, err := DB.Exec(`INSERT INTO container_exclusions (node_id, name) SELECT mac_address, $2 FROM nodes WHERE mac_address = $1
		ON CONFLICT DO NOTHING`, nodeID, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var exists bool
		if err := DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM nodes WHERE mac_address = $1)`, nodeID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return sql.ErrNoRows
		}
	}
	return nil
}

// ContainerExclusions returns the excluded container names of one node
// (nodeID set) or of every node, by node, sorted.
func ContainerExclusions(nodeID string) (map[string][]string, error) {
	if DB == nil {
		return nil, errNoDB
	}
	rows, err := DB.Query(`SELECT node_id, name FROM container_exclusions WHERE $1::varchar = '' OR node_id = $1::varchar ORDER BY node_id, name`, nodeID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string][]string{}
	for rows.Next() {
		var node, name string
		if err := rows.Scan(&node, &name); err != nil {
			return nil, err
		}
		out[node] = append(out[node], name)
	}
	return out, rows.Err()
}

// DeleteNode removes a node with its enrollment, refresh tokens and container
// exclusions in one transaction, unless it has an open job (ErrNodeBusy), so
// a busy host stays enrolled. Its jobs stay and keep the hostname; its
// conditions are left for the condition check to resolve. The caller
// disconnects the agent afterwards. sql.ErrNoRows: unknown node.
func DeleteNode(id string) error {
	if DB == nil {
		return errNoDB
	}
	tx, err := DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockNode(tx, id); err != nil {
		return err
	}
	// The enrollment first, in the order UpdateHeartbeat locks: a heartbeat
	// waiting for it finds no enrollment after this commits.
	if _, err := tx.Exec(`SELECT 1 FROM node_enrollments WHERE mac_address = $1 FOR UPDATE`, id); err != nil {
		return err
	}
	// The row lock also holds CreateJob (FOR KEY SHARE) until this commits.
	var exists int
	if err := tx.QueryRow(`SELECT 1 FROM nodes WHERE mac_address = $1 FOR UPDATE`, id).Scan(&exists); err != nil {
		return err
	}
	var open bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE node_id = $1 AND state IN ('sent','rebooting'))`, id).Scan(&open); err != nil {
		return err
	}
	if open {
		return ErrNodeBusy
	}
	for _, q := range []string{
		`DELETE FROM node_enrollments WHERE mac_address = $1`,
		`DELETE FROM container_exclusions WHERE node_id = $1`,
		`UPDATE jobs SET hostname = (SELECT hostname FROM nodes WHERE mac_address = $1) WHERE node_id = $1 AND COALESCE(hostname,'') = ''`,
		`DELETE FROM nodes WHERE mac_address = $1`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ValidContainerName matches the container names rpatch stores and sends
// to agents (the agent checks the same pattern).
var ValidContainerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
