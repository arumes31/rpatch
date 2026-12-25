//go:build integration

package db

import (
	"errors"
	"testing"
	"time"
)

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

func TestMigrationsConfigExportImport(t *testing.T) {
	useMigrated(t)
	if err := EnrollNode("n1", "nonce-n1", time.Now().Add(10*time.Minute), "tok-n1", time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateHeartbeat("n1", "host-1", "linux", "Debian", "6.1", "boot", "v1", false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := SaveNotifications(Notifications{Enabled: true, SlackURL: "https://hooks.example.com/secret", SMTPPass: "pw"}); err != nil {
		t.Fatal(err)
	}
	c, err := ExportConfig()
	if err != nil || c.Version != ConfigVersion || len(c.Schedules) != 1 || len(c.Hosts) != 1 || c.Hosts[0].Schedule != "Default" {
		t.Fatalf("export %+v %v", c, err)
	}
	if c.Notifications.SlackURL != "" || c.Notifications.SMTPPass != "" || !c.Notifications.Enabled {
		t.Fatalf("export leaks secrets: %+v", c.Notifications)
	}

	c.Schedules = append(c.Schedules, ConfigSchedule{Name: "Ring 2", Kind: KindHosts, WindowStart: "23:00", WindowEnd: "23:30",
		Timezone: "UTC", Enabled: true, BlackoutDates: []string{}, After: "Default"})
	c.Hosts[0].Schedule, c.Hosts[0].Slot, c.Hosts[0].DisplayName = "Ring 2", 70, "Mail"
	c.Hosts = append(c.Hosts, ConfigHost{ID: "missing", Schedule: "Default", ContainerMode: "off"})
	c.DailyCheck.Time = "06:15"
	c.Notifications.SlackURL = "https://hooks.example.com/secret" // what the handler restores
	hosts, err := ImportConfig(c)
	if err != nil || hosts != 1 {
		t.Fatalf("import %d %v", hosts, err)
	}
	again, _ := ExportConfig()
	if len(again.Schedules) != 2 || again.Schedules[1].After != "Default" || again.Hosts[0].Schedule != "Ring 2" ||
		again.Hosts[0].Slot != 70 || again.Hosts[0].DisplayName != "Mail" || again.DailyCheck.Time != "06:15" {
		t.Fatalf("after import %+v", again)
	}
	// Importing the same file again changes nothing and creates no schedule.
	if _, err := ImportConfig(c); err != nil {
		t.Fatal(err)
	}
	if s, _ := ListSchedules(); len(s) != 2 {
		t.Fatalf("schedules %+v", s)
	}
	// A name of the other kind is a conflict; nothing of the file is written.
	c.Schedules[1].Kind = KindContainers
	c.Schedules[1].After = ""
	c.DailyCheck.Time = "07:00"
	if _, err := ImportConfig(c); !errors.Is(err, ErrDuplicateName) {
		t.Fatalf("clash: %v", err)
	}
	if d, _ := GetDailyCheck(); d.Time != "06:15" {
		t.Fatal("failed import was not rolled back")
	}
}
