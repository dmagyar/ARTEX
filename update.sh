#!/usr/bin/env bash
# ARTEX update script: (1) Docker update (pull the new image and rebuild)  (2) local build update (rebuild the binary)
# Pairs with install.sh: install handles the first-time landing, update handles upgrading to a new version.
# DB migrations need no manual step — every time artex starts it idempotently re-runs schema.sql (including
# ADD COLUMN / CREATE INDEX IF NOT EXISTS), so "restart is the migration". Data (the pgdata volume, ./data,
# ./skills) is unaffected.
set -euo pipefail
cd "$(cd "$(dirname "$0")" && pwd)"

info(){ printf '\033[36m[*]\033[0m %s\n' "$*"; }
ok(){   printf '\033[32m[+]\033[0m %s\n' "$*"; }
warn(){ printf '\033[33m[!]\033[0m %s\n' "$*"; }
die(){  printf '\033[31m[x]\033[0m %s\n' "$*" >&2; exit 1; }
ask(){  local p="$1" d="${2:-}" a; read -rp "$p${d:+ [$d]}: " a; echo "${a:-$d}"; }

# ── Optional: sync the repo to the latest code (compose/scripts/local-build source all update via it) ───────
sync_repo(){
  [ -d .git ] && command -v git >/dev/null 2>&1 || { warn "not a git working copy, skipping git pull"; return; }
  [ "$(ask 'Pull the latest code (git pull --ff-only)? (y/n)' y)" = y ] || return
  if ! git pull --ff-only; then
    warn "git pull could not fast-forward (local changes or a branch divergence) — handle it manually and retry, using the current code for now"
  fi
}

# ── (1) Docker update ─────────────────────────────────────────
update_docker(){
  command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1 \
    || die "docker / docker compose not detected, install and deploy with ./install.sh first"
  [ -f .env ] || die ".env not found, run ./install.sh to complete the first-time deploy first"

  # Optional: upgrade to a specific version tag (leave blank to keep the ARTEX_TAG in .env, which defaults to latest)
  local tag; tag="$(ask 'Target image tag (Enter to keep .env / latest)' '')"
  if [ -n "$tag" ]; then
    if grep -q '^ARTEX_TAG=' .env; then
      sed -i.bak "s|^ARTEX_TAG=.*|ARTEX_TAG=${tag}|" .env && rm -f .env.bak
    else
      printf '\nARTEX_TAG=%s\n' "$tag" >> .env
    fi
    ok "ARTEX_TAG set to ${tag}"
  fi

  # Touch only artex: postgres is the fixed 16-alpine and doesn't need to be upgraded with it
  # (pulling it just wastes bandwidth, and a major-version change would carry compatibility risk too).
  # artex declares depends_on postgres, so an `up` naming the service will start pg automatically if it
  # isn't running, and leave an already-running one untouched without rebuilding it.
  info "Pulling the new image (artex only)…"
  docker compose pull artex
  info "Recreating and starting (artex migrates the schema automatically on restart)…"
  docker compose up -d artex
  ok "Update complete → http://localhost:8787"
  info "View logs: docker compose logs -f artex"
  info "Clean up old images (optional): docker image prune -f"
}

# ── (2) local build update ────────────────────────────────────
update_local(){
  command -v go >/dev/null 2>&1 || die "Go not found (>=1.26): https://go.dev/dl/"
  [ -f config.json ] || warn "config.json not found — for a first-time deploy use ./install.sh instead"
  ok "Go: $(go version)"

  if command -v npm >/dev/null 2>&1; then
    info "Rebuilding static frontend output…"
    ( cd web && npm ci && npm run build:static )
    rm -rf server/webui/dist && cp -r web/out server/webui/dist
    info "Recompiling the single embedded binary…"
    CGO_ENABLED=0 go build -tags embedui -trimpath -o artex ./cmd/artex
  else
    warn "npm not found: building a backend **without the embedded frontend** (the frontend needs `npm run dev` run separately)"
    CGO_ENABLED=0 go build -o artex ./cmd/artex
  fi
  ok "Build complete → ./artex"
  warn "Restart the running artex process for this to take effect (the schema migrates automatically on restart)"
}

echo "=============================="
echo "  ARTEX update"
echo "  1) Docker update (pull the new image and rebuild)"
echo "  2) Local update (rebuild with go)"
echo "=============================="
case "$(ask 'Choose' 1)" in
  1) sync_repo; update_docker ;;
  2) sync_repo; update_local ;;
  *) die "invalid choice" ;;
esac
