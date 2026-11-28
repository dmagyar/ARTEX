package agent

import (
	"log"
	"path/filepath"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/noaadapter"
)

// noaWarn returns a diagnostics sink tagging non-fatal noa messages with the
// session, routed through the package logger (agents have no per-instance one).
func noaWarn(session string) func(string) {
	return func(msg string) { log.Printf("[noa] %s: %s", session, msg) }
}

// noa is the "model-driven context compaction" mechanism introduced in norma v0.4.0, exposed as an experimental
// platform feature the user toggles in the system settings. It is mutually exclusive with the built-in compaction:
// noaadapter.Enable is the single entry point, hooking up the context taker-over (Compactor), the Compress tool and the
// three standing prompt sections in one call; not calling Enable means it is off (the built-in compaction keeps working
// as usual). The toggle is resolved by the noaEnabledFn injected into each agent and read once per run, so switching it
// only affects runs started afterwards and needs no agent rebuild.

// enableNoa wires noa into opts when the resolver reports it enabled. archiveRoot is the persistent base directory
// for the pre-compaction originals (it uses the global workDir, so every agent lands uniformly under <workDir>/noa
// instead of being scattered across task/intent directories); sessionID names the archive subdirectory beneath it
// (globally unique, so nothing collides within the same base directory).
//
// noa is an experimental feature: a wiring failure must never interrupt a real task. On an error it reports through
// onWarn and falls back to the built-in compaction.
// On success it clears opts.Compaction, so agentcore never warns about "two context managers set at once".
func enableNoa(opts *agentcore.Options, enabled func() bool, archiveRoot, sessionID string, onWarn func(string)) {
	if enabled == nil || !enabled() {
		return
	}
	if opts.OnWarn == nil {
		opts.OnWarn = onWarn
	}
	if err := noaadapter.Enable(opts, noaadapter.Options{
		ArchiveBaseDir: filepath.Join(archiveRoot, "noa"),
		SessionID:      sessionID,
		OnWarn:         onWarn,
	}); err != nil {
		if onWarn != nil {
			onWarn("Failed to enable noa compression, falling back to built-in compression:" + err.Error())
		}
		return
	}
	// Compactor overrides Compaction, but with both present agentcore warns every time; clear it explicitly.
	opts.Compaction = nil
}
