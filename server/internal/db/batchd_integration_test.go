//go:build integration

package db

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestMigrationsDeleteNodeKeepsJobs(t *testing.T) {
	useMigrated(t)
	for _, q := range []string{
		`INSERT INTO nodes (hostname, mac_address, status) VALUES ('web-1', 'n1', 'online'), ('web-2', 'n2', 'online')`,
		`INSERT INTO node_enrollments (mac_address, expires_at) VALUES ('n1', now() + interval '1 day'), ('n2', now() + interval '1 day')`,
	} {
		if _, err := DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := SetContainerExcluded("n1", "db", true); err != nil {
		t.Fatal(err)
	}
	if err := SetContainerExcluded("n1", "db", true); err != nil { // twice is fine
		t.Fatal(err)
	}
	_ = SetContainerExcluded("n1", "cache", true)
	_ = SetContainerExcluded("n2", "db", true)
	if err := SetContainerExcluded("nope", "db", true); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown node: %v", err)
	}
	if ex, err := ContainerExclusions("n1"); err != nil || len(ex) != 1 || len(ex["n1"]) != 2 || ex["n1"][0] != "cache" {
		t.Fatalf("exclusions of n1: %v %v", ex, err)
	}
	if err := SetContainerExcluded("n1", "cache", false); err != nil {
		t.Fatal(err)
	}
	if err := SaveCondition(Condition{NodeID: "n1", Event: "disk_full", Name: "web-1", FirstSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	job, err := CreateJob("n1", "check_updates", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := DeleteNode("n1"); !errors.Is(err, ErrNodeBusy) {
		t.Fatalf("open job: %v", err)
	}
	if ok, err := IsEnrolled("n1", time.Now()); err != nil || !ok {
		t.Fatalf("a busy host must stay enrolled: %v %v", ok, err)
	}
	if err := RecordResult("n1", job, "check_updates", true, "", "ok", false, 0, -1, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := DeleteNode("n1"); err != nil {
		t.Fatal(err)
	}
	if err := DeleteNode("n1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("second delete: %v", err)
	}
	jobs, err := ListJobs("", 10)
	if err != nil || len(jobs) != 1 || jobs[0].Hostname != "web-1" {
		t.Fatalf("job of the deleted node: %+v %v", jobs, err)
	}
	if j, err := GetJob(job); err != nil || j.Hostname != "web-1" {
		t.Fatalf("GetJob: %+v %v", j, err)
	}
	if ok, err := IsEnrolled("n1", time.Now()); err != nil || ok {
		t.Fatalf("deleted host still enrolled: %v %v", ok, err)
	}
	// A heartbeat that arrives after the delete must not bring the host back.
	if _, err := UpdateHeartbeat("n1", "web-1", "linux", "Debian", "6.1", "boot", "v1", false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := GetNode("n1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("heartbeat re-created the deleted host: %v", err)
	}
	if _, err := CreateJob("n1", "check_updates", "manual", ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("job for a deleted host: %v", err)
	}
	ex, _ := ContainerExclusions("")
	conds, _ := ListConditions()
	// Conditions stay for the checker's "Resolved" notice.
	if len(ex["n1"]) != 0 || len(ex["n2"]) != 1 || len(conds) != 1 {
		t.Fatalf("left over: exclusions %v conditions %v", ex, conds)
	}
}

func TestMigrationsKeepImages(t *testing.T) {
	conn, m := migrationDatabase(t)
	if err := m.Migrate(16); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`UPDATE settings SET container_cleanup = false`); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(17); err != nil {
		t.Fatal(err)
	}
	var keep int
	if err := conn.QueryRow(`SELECT container_keep_images FROM settings`).Scan(&keep); err != nil || keep != 5 {
		t.Fatalf("cleanup=false: keep %d %v", keep, err)
	}
	if _, err := conn.Exec(`UPDATE settings SET container_keep_images = 1`); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(16); err != nil {
		t.Fatal(err)
	}
	var cleanup bool
	if err := conn.QueryRow(`SELECT container_cleanup FROM settings`).Scan(&cleanup); err != nil || !cleanup {
		t.Fatalf("down: cleanup %v %v", cleanup, err)
	}
}
