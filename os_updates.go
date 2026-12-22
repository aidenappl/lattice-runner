package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/aidenappl/lattice-runner/client"
)

// OS_UPDATES_INTERVAL is how often the worker_updates report is sent. The
// first report goes out OS_UPDATES_FIRST_DELAY after start.
const (
	OS_UPDATES_INTERVAL    = 6 * time.Hour
	OS_UPDATES_FIRST_DELAY = 30 * time.Second
	osUpdatesCmdTimeout    = 2 * time.Minute
)

// The files the apt check reads. Variables so tests can point them at fixtures.
var (
	rebootRequiredPath     = "/var/run/reboot-required"
	rebootRequiredPkgsPath = "/var/run/reboot-required.pkgs"
	aptHistoryPath         = "/var/log/apt/history.log"
)

// osUpdatePackage is one pending upgrade in a worker_updates report.
type osUpdatePackage struct {
	ID             string  `json:"id"`
	Title          string  `json:"title"`
	Classification string  `json:"classification"` // "security" | "other"
	Severity       *string `json:"severity"`       // always null for apt
	RebootRequired bool    `json:"reboot_required"`
}

// osUpdatesReport is the worker_updates payload. It is read-only: the runner
// never runs apt-get update or upgrade; it reads what the system's own apt
// timers already fetched.
type osUpdatesReport struct {
	CheckedAt          time.Time         `json:"checked_at"`
	CheckOK            bool              `json:"check_ok"`
	CheckError         *string           `json:"check_error"`
	Source             string            `json:"source"`
	Pending            []osUpdatePackage `json:"pending"`
	RebootPending      bool              `json:"reboot_pending"`
	RebootPendingSince *time.Time        `json:"reboot_pending_since"`
	LastUpgradeAt      *time.Time        `json:"last_upgrade_at"`
}

// payload is the report as an OutgoingMessage payload.
func (r osUpdatesReport) payload() map[string]any {
	return map[string]any{
		"checked_at":           r.CheckedAt,
		"check_ok":             r.CheckOK,
		"check_error":          r.CheckError,
		"source":               r.Source,
		"pending":              r.Pending,
		"reboot_pending":       r.RebootPending,
		"reboot_pending_since": r.RebootPendingSince,
		"last_upgrade_at":      r.LastUpgradeAt,
	}
}

// commandRunner runs a command and returns its stdout. Swapped in tests.
type commandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func execRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, osUpdatesCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	// A stable, English output for the parser.
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	return cmd.Output()
}

// aptInstRE matches a simulated install line from apt-get -s:
//
//	Inst openssl [3.0.13-0ubuntu3.4] (3.0.13-0ubuntu3.5 Ubuntu:24.04/noble-updates, Ubuntu:24.04/noble-security [amd64])
//
// The bracketed current version is absent for a new package.
var aptInstRE = regexp.MustCompile(`^Inst (\S+)(?: \[([^\]]*)\])? \((\S+) ([^)]*)\)`)

// parseAptSimulate turns apt-get -s dist-upgrade output into pending packages.
// A package is "security" when any of its candidate origins is a -security
// pocket (Ubuntu noble-security, Debian bookworm-security / Debian-Security).
func parseAptSimulate(out []byte, rebootPkgs map[string]bool) []osUpdatePackage {
	pending := []osUpdatePackage{}
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		m := aptInstRE.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		name, from, to, origins := m[1], m[2], m[3], m[4]
		title := name + " " + to
		if from != "" {
			title = name + " " + from + " → " + to
		}
		class := "other"
		if strings.Contains(strings.ToLower(origins), "-security") {
			class = "security"
		}
		pending = append(pending, osUpdatePackage{
			ID:             name,
			Title:          title,
			Classification: class,
			RebootRequired: rebootPkgs[strings.SplitN(name, ":", 2)[0]],
		})
	}
	return pending
}

// parseLastUpgrade returns the End-Date of the newest apt history entry that
// upgraded or installed packages (unattended-upgrades or by hand). Times in
// history.log are local.
func parseLastUpgrade(log []byte, loc *time.Location) *time.Time {
	var last *time.Time
	var end *time.Time
	changed := false
	flush := func() {
		if end != nil && changed && (last == nil || end.After(*last)) {
			last = end
		}
		end, changed = nil, false
	}
	sc := bufio.NewScanner(strings.NewReader(string(log)))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024) // Upgrade: lines can be long
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "Start-Date:"):
			flush()
		case strings.HasPrefix(line, "Upgrade:"), strings.HasPrefix(line, "Install:"):
			changed = true
		case strings.HasPrefix(line, "End-Date:"):
			v := strings.Join(strings.Fields(strings.TrimPrefix(line, "End-Date:")), " ")
			if t, err := time.ParseInLocation("2006-01-02 15:04:05", v, loc); err == nil {
				end = &t
			}
		}
	}
	flush()
	return last
}

// readRebootPkgs reads /var/run/reboot-required.pkgs (one package per line).
func readRebootPkgs(path string) map[string]bool {
	pkgs := map[string]bool{}
	b, err := os.ReadFile(path)
	if err != nil {
		return pkgs
	}
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			pkgs[l] = true
		}
	}
	return pkgs
}

// checkOSUpdates builds one worker_updates report. lookPath reports whether
// apt-get exists; non-apt systems answer check_ok=false, "unsupported".
func checkOSUpdates(ctx context.Context, run commandRunner, lookPath func(string) (string, error), now time.Time) osUpdatesReport {
	r := osUpdatesReport{CheckedAt: now.UTC(), Source: "apt", Pending: []osUpdatePackage{}}
	fail := func(msg string) osUpdatesReport {
		r.CheckOK = false
		r.CheckError = &msg
		return r
	}
	if _, err := lookPath("apt-get"); err != nil {
		return fail("unsupported")
	}

	if fi, err := os.Stat(rebootRequiredPath); err == nil {
		r.RebootPending = true
		t := fi.ModTime().UTC()
		r.RebootPendingSince = &t
	}
	if b, err := os.ReadFile(aptHistoryPath); err == nil {
		if t := parseLastUpgrade(b, time.Local); t != nil {
			u := t.UTC()
			r.LastUpgradeAt = &u
		}
	}

	out, err := run(ctx, "apt-get", "-s", "-o", "Debug::NoLocking=1", "dist-upgrade")
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return fail(fmt.Sprintf("apt-get -s dist-upgrade: %v: %s", err, strings.TrimSpace(string(ee.Stderr))))
		}
		return fail(fmt.Sprintf("apt-get -s dist-upgrade: %v", err))
	}
	r.Pending = parseAptSimulate(out, readRebootPkgs(rebootRequiredPkgsPath))
	r.CheckOK = true
	return r
}

// runOSUpdates sends a worker_updates report shortly after start and then
// every OS_UPDATES_INTERVAL. An orchestrator that predates the message ignores it.
func runOSUpdates(ctx context.Context, ws *client.WSClient) {
	timer := time.NewTimer(OS_UPDATES_FIRST_DELAY)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		r := checkOSUpdates(ctx, execRunner, exec.LookPath, time.Now())
		if !r.CheckOK && r.CheckError != nil && *r.CheckError != "unsupported" {
			slog.WarnContext(ctx, "os update check failed", "component", "os-updates", "error", *r.CheckError)
		}
		wsSend(ctx, ws, "worker_updates", client.OutgoingMessage{Type: "worker_updates", Payload: r.payload()})
		timer.Reset(OS_UPDATES_INTERVAL)
	}
}
