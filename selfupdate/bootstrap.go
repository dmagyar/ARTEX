package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"
)

// smokeEnv makes the child process started by the smoke test skip Bootstrap outright.
//
// Strictly speaking nothing would break without it: the child's os.Executable() is
// brtex.new, so every path derived from it carries the .new prefix and never reaches the
// real upgrade files. But leaning on that coincidence is fragile — an explicit short
// circuit is obvious at a glance, and it saves the child one pointless disk probe.
const smokeEnv = "BRTEX_SELFUPDATE_SMOKE"

// Action is the instruction Bootstrap hands to main.
type Action int

const (
	// Continue: start the server as usual.
	Continue Action = iota
	// Restart: exit with ExitRestart right away so the supervisor script brings us back up.
	Restart
)

// State describes the upgrade state at this startup, so /api/update/check can tell the
// front end truthfully whether the last upgrade succeeded or got rolled back.
type State struct {
	Pending     bool   // swapped in, stability not yet confirmed
	RolledBack  bool   // this startup just performed an automatic rollback
	FailedStage bool   // the staged file failed verification/smoke and was discarded
	Detail      string // one-line explanation meant for the user
}

// Bootstrap runs at the very top of main, and must be called before anything listens on a
// port or opens the database.
//
// Three situations:
//
//	① a staged brtex.new exists → verify + smoke; pass and we swap in and ask for a restart, fail and we discard it and keep running the old version
//	② only the marker file is left → the swap just happened, so count one attempt; enough consecutive failures and we roll back
//	③ nothing at all → normal startup
func Bootstrap() (Action, State) {
	if os.Getenv(smokeEnv) != "" {
		return Continue, State{}
	}
	p, err := ResolvePaths()
	if err != nil {
		log.Printf("[update] skipping bootstrap: %v", err)
		return Continue, State{}
	}

	if _, err := os.Stat(p.New); err == nil {
		return applyStaged(p)
	}

	m, ok := readMarker(p.Marker)
	if !ok {
		return Continue, State{}
	}
	return confirmOrRollback(p, m)
}

// applyStaged handles the "a staged file exists" case: verify and swap, or discard on
// failure.
//
// This is the only place in the entire upgrade path that overwrites the executable, and
// the last gate — the smoke test filters out corrupted downloads, the wrong architecture,
// missing dynamic links. Let through one binary that cannot run and the supervisor script
// will raise it tirelessly over and over, with the Go code never getting a turn, so
// automatic rollback is out of the question.
func applyStaged(p Paths) (Action, State) {
	m, _ := readMarker(p.Marker)

	if err := verifyStaged(p); err != nil {
		log.Printf("[update] the staged new version failed verification and was discarded; continuing on the current version: %v", err)
		cleanStaged(p)
		_ = os.Remove(p.Marker)
		return Continue, State{FailedStage: true, Detail: "New version failed verification and was discarded:" + err.Error()}
	}

	if err := swap(p); err != nil {
		log.Printf("[update] swap-in failed, continuing on the current version: %v", err)
		cleanStaged(p)
		_ = os.Remove(p.Marker)
		return Continue, State{FailedStage: true, Detail: "Swap-in failed:" + err.Error()}
	}

	// The swap succeeded. Keep the marker and let the next startup (which now runs the new
	// version) decide whether it is stable.
	m.Attempts = 0
	if m.StagedAt == 0 {
		m.StagedAt = time.Now().Unix()
	}
	if err := writeMarker(p.Marker, m); err != nil {
		log.Printf("[update] failed to write the upgrade marker (lost automatic rollback capability): %v", err)
	}
	log.Printf("[update] swapped in %s, exiting to restart (exit %d)", orUnknown(m.To), ExitRestart)
	return Restart, State{Pending: true}
}

// confirmOrRollback handles "the startup after a swap": count attempts, and put the old
// version back once the limit is exceeded.
//
// The counter only increments once Go code is running, so what it covers is "executes but
// crashes during initialization" (incompatible config, port already taken, a blown DB
// migration); "cannot exec at all" is caught by the smoke test before the swap. Only the
// two together make the coverage complete.
func confirmOrRollback(p Paths, m marker) (Action, State) {
	m.Attempts++
	if m.Attempts > maxAttempts {
		if err := rollback(p); err != nil {
			// If even the rollback failed, stop restarting or we end up in an endless
			// restart loop. Clear the marker and let the process start from whatever it has
			// now — if it cannot start, the user can at least read the reason in the log.
			log.Printf("[update] new version failed to start %d times in a row, and rollback also failed: %v", maxAttempts, err)
			_ = os.Remove(p.Marker)
			return Continue, State{Detail: "New version failed to start and rollback also failed:" + err.Error()}
		}
		log.Printf("[update] new version failed to start %d times in a row; rolled back to %s, exiting to restart (exit %d)",
			maxAttempts, orUnknown(m.From), ExitRestart)
		_ = os.Remove(p.Marker)
		return Restart, State{RolledBack: true, Detail: fmt.Sprintf("New version failed to start; rolled back to %s", orUnknown(m.From))}
	}
	if err := writeMarker(p.Marker, m); err != nil {
		log.Printf("[update] failed to update the upgrade marker: %v", err)
	}
	log.Printf("[update] new version starting (attempt %d/%d); the upgrade will be confirmed after stable operation",
		m.Attempts, maxAttempts)
	return Continue, State{Pending: true}
}

// Settle confirms the new version is running stably and clears the upgrade marker.
//
// main calls it on a delay once the HTTP listener is up: only surviving that stretch
// counts. Otherwise the marker stays where it is, and the next startup keeps adding to the
// attempt count until rollback fires.
func Settle() {
	p, err := ResolvePaths()
	if err != nil {
		return
	}
	settle(p)
}

func settle(p Paths) {
	if _, ok := readMarker(p.Marker); !ok {
		return // not a post-upgrade startup, nothing to do
	}
	if err := os.Remove(p.Marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("[update] failed to clear the upgrade marker: %v", err)
		return
	}
	log.Printf("[update] new version is running stably, upgrade complete (previous version kept as %s)", p.Old)
}

// SettleDelay is the uptime needed to conclude that "the new version survived".
const SettleDelay = 30 * time.Second

// verifyStaged checks the staged file: compare the SHA256 first, then actually run it once.
func verifyStaged(p Paths) error {
	want, err := os.ReadFile(p.Sum)
	if err != nil {
		return fmt.Errorf("read checksum: %w", err)
	}
	got, err := fileSHA256(p.New)
	if err != nil {
		return fmt.Errorf("compute checksum: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(string(want)), got) {
		return errors.New("SHA256 mismatch (download corrupted or tampered with)")
	}
	return smokeTest(p.New)
}

// smokeTest starts the new binary with -h to confirm it really can execute on this system.
// That filters a whole class of problems: a truncated download, the wrong architecture
// (exec format error), missing dependencies.
func smokeTest(bin string) error {
	if err := os.Chmod(bin, 0o755); err != nil {
		return fmt.Errorf("grant execute permission: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, "-h")
	cmd.Env = append(os.Environ(), smokeEnv+"=1")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return errors.New("Smoke test timed out (the new binary did not respond)")
	}
	if err != nil {
		snippet := strings.TrimSpace(string(out))
		if len(snippet) > 300 {
			snippet = snippet[:300] + "…"
		}
		return fmt.Errorf("Smoke test failed: %v: %s", err, snippet)
	}
	return nil
}

// swap replaces the current binary with the staged new version.
//
// Both Unix and Windows allow renaming a running executable (what Windows forbids is
// deleting or overwriting one — rename is not among them), so no per-platform split is
// needed here, nor do we have to stop ourselves first.
func swap(p Paths) error {
	// rename on Windows will not overwrite an existing target, so the .old left behind by
	// the previous upgrade has to be cleared first.
	if err := os.Remove(p.Old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clean up old backup %s: %w", p.Old, err)
	}
	if err := os.Rename(p.Current, p.Old); err != nil {
		return fmt.Errorf("back up current version: %w", err)
	}
	if err := os.Rename(p.New, p.Current); err != nil {
		// The swap failed but the current version is already moved away, so it must go back
		// exactly as it was, or the next startup has no executable to run.
		if rerr := os.Rename(p.Old, p.Current); rerr != nil {
			return fmt.Errorf("failed to install new version (%v), and restoring the current version also failed: %w", err, rerr)
		}
		return fmt.Errorf("install new version: %w", err)
	}
	_ = os.Remove(p.Sum)
	return nil
}

// rollback restores the old version that swap backed up.
func rollback(p Paths) error {
	if _, err := os.Stat(p.Old); err != nil {
		return fmt.Errorf("no backup available to roll back %s: %w", p.Old, err)
	}
	// Move the version that cannot start aside to .failed for diagnosis instead of deleting
	// it outright.
	failed := p.Current + ".failed"
	_ = os.Remove(failed)
	if err := os.Rename(p.Current, failed); err != nil {
		return fmt.Errorf("move aside the failed version: %w", err)
	}
	if err := os.Rename(p.Old, p.Current); err != nil {
		return fmt.Errorf("restore old version: %w", err)
	}
	return nil
}

// Rollback is the implementation behind /api/update/rollback: step back to the previous
// version on purpose. It only performs the swap and likewise leaves the restart to the
// supervisor script (the caller then exits with ExitRestart).
func Rollback() error {
	p, err := ResolvePaths()
	if err != nil {
		return err
	}
	if _, err := os.Stat(p.Old); err != nil {
		return errors.New("no previous version available to roll back (" + p.Old + " does not exist)")
	}
	cleanStaged(p)
	if err := smokeTest(p.Old); err != nil {
		return fmt.Errorf("the previous version cannot be executed, refusing to roll back: %w", err)
	}
	// Swap the current version with the backup: after rolling back we can still roll back
	// again.
	tmp := p.Current + ".swap"
	_ = os.Remove(tmp)
	if err := os.Rename(p.Current, tmp); err != nil {
		return fmt.Errorf("move aside current version: %w", err)
	}
	if err := os.Rename(p.Old, p.Current); err != nil {
		_ = os.Rename(tmp, p.Current)
		return fmt.Errorf("install previous version: %w", err)
	}
	if err := os.Rename(tmp, p.Old); err != nil {
		log.Printf("[update] failed to tidy backups after rollback (does not affect operation): %v", err)
	}
	_ = os.Remove(p.Marker)
	return nil
}

// HasBackup reports whether a previous version exists to roll back to, so the front end
// can decide whether to show the rollback button.
func HasBackup() bool {
	p, err := ResolvePaths()
	if err != nil {
		return false
	}
	_, err = os.Stat(p.Old)
	return err == nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown version"
	}
	return s
}
