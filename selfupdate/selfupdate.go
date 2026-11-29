// Package selfupdate implements BRTEX's one-click update from the web page: it pulls the
// new binary from a GitHub Release, verifies and stages it, then swaps it in atomically on
// the next startup.
//
// The overall division of labour (see start.sh / start.bat):
//
//	startup script = a dumb supervisor loop, responsible only for "once the process exits, decide from the exit code whether to raise it again"
//	this package   = all of the error-prone logic (download / SHA256 verification / smoke test / swap / rollback on failure)
//
// The swap lives in Go rather than in a script because sha256 verification and the smoke
// test would need two separate implementations across sh and bat (sha256sum / shasum /
// certutil), and this is exactly the step that cannot be wrong — swap in a binary that
// cannot run and the supervisor faithfully raises it again and again, while the user has to
// get onto the machine and rescue it by hand.
//
// One complete upgrade spans three process starts:
//
//	① the old server receives /api/update/apply → download + verify → stage brtex.new → exit 75
//	② the script raises the old version again → Bootstrap finds brtex.new → verify + smoke → swap → exit 75
//	③ the script raises it again, now the new version → Bootstrap counts one attempt → clears the marker after a successful start
//
// Any step that fails falls back to the old version: at ② a failed verification deletes
// the staged file and keeps running the old version; at ③ three consecutive runs that never
// reach clearing the marker (it crashes as soon as it starts) automatically puts brtex.old
// back.
package selfupdate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ExitRestart is the "supervisor, please raise me again" exit code (EX_TEMPFAIL). The
// startup script reruns immediately when it sees it, without counting it toward crash
// backoff. 0 means the user stopped it normally (the script leaves its loop); anything else
// counts as a crash.
const ExitRestart = 75

// maxAttempts is how many startup attempts are allowed after a swap. Every start of the new
// version adds 1 to the counter, and surviving settleDelay clears the marker; maxAttempts
// crashes in a row mean the new version cannot start at all, so we roll back automatically.
const maxAttempts = 3

// Paths is every file one upgrade involves, all of them hung off **the directory that holds
// the executable**. Deliberately not CWD: when running as a service the working directory
// may be / or any other path, and using CWD would drop the staged file somewhere else and
// break the swap logic outright.
type Paths struct {
	Dir     string // the directory holding the executable
	Current string // the binary currently running           brtex      / brtex.exe
	New     string // the staged new version                 brtex.new  / brtex.new.exe
	Sum     string // sha256 of the new version (hex)        brtex.new.sha256 / brtex.new.exe.sha256
	Old     string // the old version backed up before swapping brtex.old / brtex.old.exe
	Marker  string // upgrade state marker                   brtex.upgrade.json
}

// ResolvePaths derives every upgrade path from the current executable.
//
// On Windows .new/.old must also carry the .exe suffix, or both the smoke test and running
// the binary after a swap would fail, so the suffix is stripped before joining and
// reattached — that is what keeps the naming symmetric on both platforms.
func ResolvePaths() (Paths, error) {
	exe, err := os.Executable()
	if err != nil {
		return Paths{}, fmt.Errorf("locate executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	dir := filepath.Dir(exe)
	name := filepath.Base(exe)
	ext := filepath.Ext(name) // ".exe" on Windows, usually empty on Unix
	stem := strings.TrimSuffix(name, ext)

	join := func(suffix string) string { return filepath.Join(dir, stem+suffix+ext) }
	return Paths{
		Dir:     dir,
		Current: exe,
		New:     join(".new"),
		Sum:     join(".new") + ".sha256",
		Old:     join(".old"),
		Marker:  filepath.Join(dir, stem+".upgrade.json"),
	}, nil
}

// marker records the progress of one swap, so an automatic rollback can trigger when the
// new version will not start.
type marker struct {
	From     string `json:"from"`     // version before the upgrade
	To       string `json:"to"`       // target version
	Attempts int    `json:"attempts"` // startup attempts already made since the swap
	StagedAt int64  `json:"staged_at"`
}

func readMarker(path string) (marker, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return marker{}, false
	}
	var m marker
	if json.Unmarshal(b, &m) != nil {
		return marker{}, false
	}
	return m, true
}

func writeMarker(path string, m marker) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// cleanStaged removes the staged file. A successful swap, a failed verification and a user
// cancellation all come through it, so a leftover brtex.new cannot be retried on the next
// startup.
func cleanStaged(p Paths) {
	_ = os.Remove(p.New)
	_ = os.Remove(p.Sum)
}

// CompareVersions compares two version numbers and returns -1/0/1 (a<b / a==b / a>b).
// ok=false means at least one side is not a comparable version number — a local development
// build's "dev", say, or the "0.3.7-2-gabc1234-dirty" that git describe produces — and then
// the caller should disable one-click update, or it would "upgrade" an in-development build
// to a stable release and overwrite uncommitted changes.
func CompareVersions(a, b string) (int, bool) {
	av, aok := parseVersion(a)
	bv, bok := parseVersion(b)
	if !aok || !bok {
		return 0, false
	}
	for i := range 3 {
		if av[i] != bv[i] {
			if av[i] < bv[i] {
				return -1, true
			}
			return 1, true
		}
	}
	return 0, true
}

// parseVersion parses a version of the form "v0.3.7" / "0.3.7" into a [3]int.
//
// Only a clean three-part form is accepted: for non-tag builds build.sh uses git describe,
// which produces suffixed versions like "0.3.7-2-gabc1234", and those must be judged not
// comparable rather than read as 0.3.7 — otherwise a development build would be mistaken for
// "already up to date" or get overwritten by a stable release.
func parseVersion(s string) ([3]int, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return [3]int{}, false
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

// InDocker reports whether the process is running inside a container. Under Docker the swap
// writes to the container's writable layer, so recreating the container with
// `docker compose up -d` reverts to the version the image ships — expected behaviour (by
// then the user is pulling a new image anyway), but the front end needs to be able to say so
// plainly.
func InDocker() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	b, err := os.ReadFile("/proc/1/cgroup")
	if err != nil {
		return false
	}
	s := string(b)
	return strings.Contains(s, "docker") || strings.Contains(s, "containerd")
}
