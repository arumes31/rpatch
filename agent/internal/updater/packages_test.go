package updater

import (
	"fmt"
	"testing"
)

func TestPendingPackages(t *testing.T) {
	apt := "Reading package lists...\n" +
		"Inst libc6 [2.36-9] (2.36-9+deb12u1 Debian-Security:12/stable-security [amd64])\n" +
		"Inst bash [5.2-1] (5.2-2 Debian:12.8/stable [amd64])\n" +
		"Inst linux-image-6.1.0-30-amd64 (6.1.124-1 Debian:12.9/stable [amd64])\n" +
		"Conf libc6 (2.36-9+deb12u1 Debian-Security:12/stable-security [amd64])\n"
	got := fmt.Sprint(PendingPackages(&AptManager{}, apt))
	want := "[{libc6 2.36-9 2.36-9+deb12u1 true} {bash 5.2-1 5.2-2 false} {linux-image-6.1.0-30-amd64  6.1.124-1 false}]"
	if got != want {
		t.Errorf("apt:\n got %s\nwant %s", got, want)
	}
	apk := "Installed:                                Available:\nbusybox-1.36.1-r29                      < 1.36.1-r31\nmusl-1.2.5-r0                           < 1.2.5-r1\n"
	if got := fmt.Sprint(PendingPackages(&ApkManager{}, apk)); got != "[{busybox 1.36.1-r29 1.36.1-r31 false} {musl 1.2.5-r0 1.2.5-r1 false}]" {
		t.Errorf("apk: %s", got)
	}
	if PendingPackages(&DnfManager{}, "x") != nil {
		t.Error("unknown format must return nil")
	}
	if len(PendingPackages(&AptManager{}, "nothing\n")) != 0 {
		t.Error("no upgrades")
	}
}
