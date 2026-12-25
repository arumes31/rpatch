package db

import (
	"database/sql"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// AuditEntry is one recorded admin action.
type AuditEntry struct {
	ID     int64     `json:"id"`
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"` // ui (session) or api (Bearer token)
	IP     string    `json:"ip"`
	Action string    `json:"action"`
	Target string    `json:"target"`
	Detail string    `json:"detail"`
}

// Clip removes control characters from s and shortens it to at most n runes (PostgreSQL VARCHAR(n) counts characters).
func Clip(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// AddAudit records an entry.
func AddAudit(e AuditEntry) error {
	if DB == nil {
		return errNoDB
	}
	_, err := DB.Exec(`INSERT INTO audit_log (actor, ip, action, target, detail) VALUES ($1, $2, $3, $4, $5)`,
		Clip(e.Actor, 8), Clip(e.IP, 64), Clip(e.Action, 100), Clip(e.Target, 255), Clip(e.Detail, 255))
	return err
}

// ListAudit returns up to limit entries, newest first, with an ID below
// before (0: from the newest).
func ListAudit(limit int, before int64) ([]AuditEntry, error) {
	if DB == nil {
		return nil, errNoDB
	}
	var rows *sql.Rows
	var err error
	if before == 0 {
		rows, err = DB.Query(`SELECT id, at, actor, ip, action, target, detail FROM audit_log ORDER BY id DESC LIMIT $1`, limit)
	} else {
		rows, err = DB.Query(`SELECT id, at, actor, ip, action, target, detail FROM audit_log WHERE id < $2::bigint ORDER BY id DESC LIMIT $1`, limit, before)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.ID, &e.At, &e.Actor, &e.IP, &e.Action, &e.Target, &e.Detail); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// PurgeAudit deletes entries older than days.
func PurgeAudit(days int) error {
	if DB == nil {
		return errNoDB
	}
	_, err := DB.Exec(`DELETE FROM audit_log WHERE at < CURRENT_TIMESTAMP - make_interval(days => $1::int)`, days)
	return err
}
