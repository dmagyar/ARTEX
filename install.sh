#!/usr/bin/env bash
# BRTEX install script: (1) all-Docker  (2) build-and-run locally
set -euo pipefail
cd "$(cd "$(dirname "$0")" && pwd)"

info(){ printf '\033[36m[*]\033[0m %s\n' "$*"; }
ok(){   printf '\033[32m[+]\033[0m %s\n' "$*"; }
warn(){ printf '\033[33m[!]\033[0m %s\n' "$*"; }
die(){  printf '\033[31m[x]\033[0m %s\n' "$*" >&2; exit 1; }
ask(){  local p="$1" d="${2:-}" a; read -rp "$p${d:+ [$d]}: " a; echo "${a:-$d}"; }
rand(){ head -c 18 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 24; }

# ── docker environment detection / auto-install ───────────────
ensure_docker(){
  if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
    ok "docker and docker compose detected"; return
  fi
  warn "docker / docker compose not detected"
  case "$(uname -s)" in
    Linux)
      if [ "$(ask 'Install Docker automatically? (y/n)' y)" = y ]; then
        curl -fsSL https://get.docker.com | sh
        sudo usermod -aG docker "$USER" || true
        ok "Docker installed (the group change needs a re-login before it works without sudo)"
      else
        die "install docker yourself and try again"
      fi ;;
    Darwin) die "On macOS, install Docker Desktop: https://www.docker.com/products/docker-desktop/" ;;
    *)      die "install docker yourself and try again" ;;
  esac
}

# ── (1) all-Docker ────────────────────────────────────────────
install_docker(){
  ensure_docker
  if [ ! -f .env ]; then
    cp .env.example .env 2>/dev/null || true
    local pw key
    pw="$(ask 'Postgres password (Enter to generate one randomly)' "$(rand)")"
    key="$(ask 'ANTHROPIC_API_KEY (may be left empty, configure it later in the UI)' '')"
    sed -i.bak "s|^POSTGRES_PASSWORD=.*|POSTGRES_PASSWORD=${pw}|" .env
    sed -i.bak "s|^ANTHROPIC_API_KEY=.*|ANTHROPIC_API_KEY=${key}|" .env
    rm -f .env.bak
    ok ".env generated (POSTGRES_PASSWORD set)"
  else
    info "Reusing the existing .env"
  fi
  info "Pulling images and starting…"
  docker compose pull || true
  docker compose up -d
  ok "Started → http://localhost:8787"
  info "View logs: docker compose logs -f brtex"
}

# ── (2) build-and-run locally ─────────────────────────────────
install_local(){
  echo "Database setup method:"
  echo "  1) Connect to an existing PostgreSQL"
  echo "  2) Start a PostgreSQL with Docker (requires docker)"
  case "$(ask 'Choose' 1)" in
    2)
      ensure_docker
      local pw; pw="$(ask 'Postgres password (Enter for random)' "$(rand)")"
      docker run -d --name brtex-pg -p 5432:5432 \
        -e POSTGRES_USER=brtex -e POSTGRES_PASSWORD="$pw" -e POSTGRES_DB=brtex \
        -v brtex-pg:/var/lib/postgresql/data postgres:16-alpine
      DB_HOST=127.0.0.1 DB_PORT=5432 DB_USER=brtex DB_PASS="$pw" DB_NAME=brtex DB_SSL=disable ;;
    *)
      DB_HOST="$(ask 'Database host' 127.0.0.1)"
      DB_PORT="$(ask 'Port' 5432)"
      DB_USER="$(ask 'User' brtex)"
      DB_PASS="$(ask 'Password' '')"
      DB_NAME="$(ask 'Database name' brtex)"
      DB_SSL="$(ask 'sslmode (disable/require)' disable)" ;;
  esac

  # Generate config.json
  cat > config.json <<JSON
{
  "database": {
    "host": "${DB_HOST}",
    "port": ${DB_PORT},
    "user": "${DB_USER}",
    "password": "${DB_PASS}",
    "dbname": "${DB_NAME}",
    "sslmode": "${DB_SSL}"
  }
}
JSON
  ok "config.json generated"

  # go environment check
  command -v go >/dev/null 2>&1 || die "Go not found, please install Go (>=1.26) first: https://go.dev/dl/"
  ok "Go: $(go version)"

  # The embedded frontend needs node to produce the static output
  if command -v npm >/dev/null 2>&1; then
    info "Building static frontend output…"
    ( cd web && npm ci && npm run build:static )
    rm -rf server/webui/dist && cp -r web/out server/webui/dist
    info "Compiling the single embedded binary…"
    CGO_ENABLED=0 go build -tags embedui -trimpath -o brtex ./cmd/brtex
  else
    warn "npm not found: will build a backend **without the embedded frontend** (the frontend needs `npm run dev` run separately)"
    CGO_ENABLED=0 go build -o brtex ./cmd/brtex
  fi
  ok "Build complete → ./brtex"

  info "Starting… (Ctrl-C to exit)"
  ./brtex
}

echo "=============================="
echo "  BRTEX install"
echo "  1) All-Docker install"
echo "  2) Local run (go build)"
echo "=============================="
case "$(ask 'Choose' 1)" in
  1) install_docker ;;
  2) install_local ;;
  *) die "invalid choice" ;;
esac
