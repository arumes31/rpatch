//go:build integration

package db

import "testing"

// useMigrated points DB at a fully migrated, empty test schema.
func useMigrated(t *testing.T) {
	t.Helper()
	conn, m := migrationDatabase(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	previous := DB
	DB = conn
	t.Cleanup(func() { DB = previous })
}

// The TestMigrations prefix keeps these in the CI integration run.
func TestMigrationsAuditLog(t *testing.T) {
	useMigrated(t)
	for _, a := range []string{"sign-in", "schedule changed", "sign-out"} {
		if err := AddAudit(AuditEntry{Actor: "ui", IP: "192.0.2.1", Action: a, Detail: "204"}); err != nil {
			t.Fatal(err)
		}
	}
	page, err := ListAudit(2, 0)
	if err != nil || len(page) != 2 || page[0].Action != "sign-out" || page[1].Action != "schedule changed" {
		t.Fatalf("first page %+v %v", page, err)
	}
	rest, err := ListAudit(2, page[1].ID)
	if err != nil || len(rest) != 1 || rest[0].Action != "sign-in" || rest[0].IP != "192.0.2.1" {
		t.Fatalf("next page %+v %v", rest, err)
	}
	if _, err := DB.Exec(`UPDATE audit_log SET at = at - INTERVAL '31 days' WHERE action = 'sign-in'`); err != nil {
		t.Fatal(err)
	}
	if err := PurgeAudit(30); err != nil {
		t.Fatal(err)
	}
	if all, _ := ListAudit(10, 0); len(all) != 2 {
		t.Fatalf("after purge %+v", all)
	}
}
