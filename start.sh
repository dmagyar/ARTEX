#!/bin/sh
# ARTEX supervisor launch script (Linux / macOS / Docker ENTRYPOINT)
#
# Usage:
#   ./start.sh                       Run in the foreground (Ctrl-C to stop)
#   nohup ./start.sh >artex.log 2>&1 &   Keep it running in the background
#   ./start.sh -addr :9000           Extra arguments are passed through to artex verbatim
#
# It does exactly one thing: start artex, and after the process exits decide whether to
# relaunch it based on the exit code.
#
#   0      user stopped it normally   → exit the loop
#   75     program requested restart  → rerun immediately (the page clicked "One-click update" or "Roll back")
#   other  crash                     → rerun after a backoff (1→2→4… up to 60 seconds)
#
# Downloading, SHA256 verification and swapping are deliberately not done here: that logic
# would have to be written twice, once in sh and once in bat, and it is precisely the step that
# can least afford a mistake — once a non-working binary is swapped in, this script will
# faithfully keep relaunching it, and the user can only rescue it by hand on the machine. So all
# verification/swapping stays in Go (the selfupdate package), done by artex itself at startup,
# keeping this script dead simple.
set -u

cd "$(dirname "$0")" || exit 1

BIN=./artex
[ -x "$BIN" ] || { echo "[artex] executable not found: $BIN" >&2; exit 1; }

RESTART_CODE=75
MAX_DELAY=60

child=0
stopping=0

# Forward the stop signal to the artex process itself.
#
# This is required under Docker: docker stop sends SIGTERM only to PID 1 (i.e. this script),
# not to the child process. Without forwarding, artex never receives the signal and can't do a
# graceful shutdown — it gets hard-killed by SIGKILL after 10 seconds, cutting any running task
# off mid-flight.
forward() {
	stopping=1
	if [ "$child" -ne 0 ]; then
		kill -TERM "$child" 2>/dev/null || true
	fi
}
trap forward INT TERM

delay=1
while :; do
	"$BIN" "$@" &
	child=$!

	# A signal interrupts wait and makes it return >128. At that point the child process is
	# still doing its graceful shutdown, so we must wait once more to get its real exit code.
	wait "$child"
	code=$?
	if [ "$code" -gt 128 ]; then
		wait "$child"
		code=$?
	fi
	child=0

	if [ "$stopping" -eq 1 ]; then
		echo "[artex] stopped"
		exit 0
	fi

	case "$code" in
		0)
			echo "[artex] exited normally"
			exit 0
			;;
		"$RESTART_CODE")
			# An update/rollback is staged: after rerunning, artex will complete the swap at
			# startup (see selfupdate.Bootstrap).
			echo "[artex] restart requested (applying new version)..."
			delay=1
			;;
		*)
			echo "[artex] abnormal exit (code=$code), restarting in ${delay}s" >&2
			sleep "$delay"
			delay=$((delay * 2))
			[ "$delay" -gt "$MAX_DELAY" ] && delay=$MAX_DELAY
			;;
	esac
done
