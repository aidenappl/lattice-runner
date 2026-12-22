package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const aptSimFixture = `NOTE: This is only a simulation!
Reading package lists...
Building dependency tree...
The following packages will be upgraded:
  linux-image-generic openssl tzdata
Inst openssl [3.0.13-0ubuntu3.4] (3.0.13-0ubuntu3.5 Ubuntu:24.04/noble-updates, Ubuntu:24.04/noble-security [amd64])
Inst tzdata [2024a-3ubuntu1.1] (2025b-0ubuntu0.24.04 Ubuntu:24.04/noble-updates [all])
Inst linux-image-generic [6.8.0-50.51] (6.8.0-51.52 Ubuntu:24.04/noble-security [amd64])
Inst linux-image-6.8.0-51-generic (6.8.0-51.52 Ubuntu:24.04/noble-security [amd64])
Inst libssl3t64:amd64 [3.0.13-0ubuntu3.4] (3.0.13-0ubuntu3.5 Debian-Security:12/stable-security [amd64])
Conf openssl (3.0.13-0ubuntu3.5 Ubuntu:24.04/noble-updates, Ubuntu:24.04/noble-security [amd64])
`

func TestParseAptSimulate(t *testing.T) {
	got := parseAptSimulate([]byte(aptSimFixture), map[string]bool{"linux-image-generic": true, "libssl3t64": true})
	want := []osUpdatePackage{
		{ID: "openssl", Title: "openssl 3.0.13-0ubuntu3.4 → 3.0.13-0ubuntu3.5", Classification: "security"},
		{ID: "tzdata", Title: "tzdata 2024a-3ubuntu1.1 → 2025b-0ubuntu0.24.04", Classification: "other"},
		{ID: "linux-image-generic", Title: "linux-image-generic 6.8.0-50.51 → 6.8.0-51.52", Classification: "security", RebootRequired: true},
		{ID: "linux-image-6.8.0-51-generic", Title: "linux-image-6.8.0-51-generic 6.8.0-51.52", Classification: "security"},
		{ID: "libssl3t64:amd64", Title: "libssl3t64:amd64 3.0.13-0ubuntu3.4 → 3.0.13-0ubuntu3.5", Classification: "security", RebootRequired: true},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d packages, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].ID != want[i].ID || got[i].Title != want[i].Title || got[i].Classification != want[i].Classification ||
			got[i].RebootRequired != want[i].RebootRequired || got[i].Severity != nil {
			t.Errorf("package %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if p := parseAptSimulate([]byte("0 upgraded, 0 newly installed\n"), nil); p == nil || len(p) != 0 {
		t.Errorf("no upgrades: got %#v, want empty non-nil slice", p)
	}
}

const aptHistoryFixture = `
Start-Date: 2026-12-18  06:10:01
Commandline: /usr/bin/unattended-upgrade
Upgrade: openssl:amd64 (3.0.13-0ubuntu3.3, 3.0.13-0ubuntu3.4)
End-Date: 2026-12-18  06:10:44

Start-Date: 2026-12-20  06:12:01
Commandline: /usr/bin/unattended-upgrade
Upgrade: tzdata:amd64 (2024a-3ubuntu1, 2024a-3ubuntu1.1)
End-Date: 2026-12-20  06:12:33

Start-Date: 2026-12-21  09:00:00
Commandline: apt-get remove foo
Remove: foo:amd64 (1.0)
End-Date: 2026-12-21  09:00:05
`

func TestParseLastUpgrade(t *testing.T) {
	tests := []struct {
		name string
		log  string
		want string
	}{
		{"newest upgrade, ignoring removals", aptHistoryFixture, "2026-12-20T06:12:33Z"},
		{"empty", "", ""},
		{"unterminated entry", "Start-Date: 2026-12-20  06:12:01\nUpgrade: x (1, 2)\n", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseLastUpgrade([]byte(tc.log), time.UTC)
			if tc.want == "" {
				if got != nil {
					t.Fatalf("got %v, want nil", got)
				}
				return
			}
			if got == nil || got.Format(time.RFC3339) != tc.want {
				t.Fatalf("got %v, want %s", got, tc.want)
			}
		})
	}
}

func TestCheckOSUpdates(t *testing.T) {
	dir := t.TempDir()
	rebootRequiredPath = filepath.Join(dir, "reboot-required")
	rebootRequiredPkgsPath = filepath.Join(dir, "reboot-required.pkgs")
	aptHistoryPath = filepath.Join(dir, "history.log")
	t.Cleanup(func() {
		rebootRequiredPath, rebootRequiredPkgsPath, aptHistoryPath =
			"/var/run/reboot-required", "/var/run/reboot-required.pkgs", "/var/log/apt/history.log"
	})
	hasApt := func(string) (string, error) { return "/usr/bin/apt-get", nil }
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	t.Run("unsupported", func(t *testing.T) {
		r := checkOSUpdates(context.Background(), nil, func(string) (string, error) { return "", errors.New("not found") }, now)
		if r.CheckOK || r.CheckError == nil || *r.CheckError != "unsupported" || r.Source != "apt" || r.Pending == nil {
			t.Fatalf("got %+v", r)
		}
	})

	t.Run("apt fails", func(t *testing.T) {
		run := func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("exit status 100") }
		r := checkOSUpdates(context.Background(), run, hasApt, now)
		if r.CheckOK || r.CheckError == nil {
			t.Fatalf("got %+v", r)
		}
	})

	t.Run("pending and reboot", func(t *testing.T) {
		if err := os.WriteFile(rebootRequiredPath, []byte("*** System restart required ***\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		since := time.Date(2026, 12, 20, 6, 12, 40, 0, time.UTC)
		if err := os.Chtimes(rebootRequiredPath, since, since); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rebootRequiredPkgsPath, []byte("linux-image-generic\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(aptHistoryPath, []byte(aptHistoryFixture), 0o644); err != nil {
			t.Fatal(err)
		}
		var gotArgs []string
		run := func(_ context.Context, name string, args ...string) ([]byte, error) {
			gotArgs = append([]string{name}, args...)
			return []byte(aptSimFixture), nil
		}
		r := checkOSUpdates(context.Background(), run, hasApt, now)
		if !r.CheckOK || r.CheckError != nil || len(r.Pending) != 5 {
			t.Fatalf("got %+v", r)
		}
		if gotArgs[0] != "apt-get" || gotArgs[1] != "-s" || gotArgs[len(gotArgs)-1] != "dist-upgrade" {
			t.Errorf("ran %v; must be a simulation only", gotArgs)
		}
		if !r.RebootPending || r.RebootPendingSince == nil || !r.RebootPendingSince.Equal(since) {
			t.Errorf("reboot: %v %v", r.RebootPending, r.RebootPendingSince)
		}
		if !r.Pending[2].RebootRequired || r.LastUpgradeAt == nil || !r.CheckedAt.Equal(now) {
			t.Errorf("got %+v", r)
		}
	})
}
