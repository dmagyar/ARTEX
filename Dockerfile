# syntax=docker/dockerfile:1
#
# Runtime image (nothing is compiled inside it): installs the usual tools and drops in a
# **prebuilt Linux single binary**. The CI binaries job cross-compiles it (pure Go, no QEMU)
# and places it per target architecture at dist/<TARGETARCH>/brtex in the build context, so a
# multi-arch build only has to emulate the apt layer for arm64 instead of the Next/Go compile,
# which is far faster.
#
# To build the image manually and locally, prepare the binary yourself first:
#   cd web && npm run build:static && cd ..
#   cp -r web/out server/webui/dist
#   CGO_ENABLED=0 GOARCH=amd64 go build -tags embedui -o dist/amd64/brtex ./cmd/brtex
#   docker build -t brtex:local .
FROM python:3.12-slim-bookworm
ARG TARGETARCH
# Usual tools: ripgrep / curl / vim, plus a set of recon staples (add or drop as needed).
# Node comes from NodeSource 20.x: bookworm's own apt nodejs is 18 and Playwright needs >=20.
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates ripgrep curl wget vim git jq unzip \
      dnsutils iputils-ping netcat-openbsd inetutils-telnet whois nmap \
    && curl -fsSL https://deb.nodesource.com/setup_20.x | bash - \
    && apt-get install -y --no-install-recommends nodejs \
    && rm -rf /var/lib/apt/lists/*
# Preinstall the Playwright MCP and CLI (globally) so the runtime never downloads via npx.
# @playwright/mcp: the browser MCP just runs `npx @playwright/mcp` (installed globally, so no -y/@latest needed).
# @playwright/cli: provides playwright-cli; --help right after installing checks that it runs.
# Then install playwright (browser management) and use --with-deps to preseed chromium and its
# system dependencies, so the MCP/CLI work on first start inside the container with no browser download.
RUN npm install -g @playwright/mcp@latest @playwright/cli@latest playwright@latest \
    && playwright-cli --help \
    && playwright install --with-deps chromium \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app
# Prebuilt binary for the matching architecture (dist/amd64/brtex or dist/arm64/brtex)
COPY dist/${TARGETARCH}/brtex /app/brtex
# Supervisor start script: once the process exits it decides whether to relaunch based on the exit code, and the page's one-click update relies on it to swap in the new build.
# It also forwards SIGTERM to brtex, because docker stop only sends the signal to PID 1 —
# without the forward brtex never receives it, cannot shut down gracefully, and is hard-killed by SIGKILL after 10 seconds.
COPY start.sh /app/start.sh
RUN chmod +x /app/brtex /app/start.sh
COPY skills/ /app/skills/
# data/ (SQLite + jwt.key) persistence point
VOLUME ["/app/data"]
EXPOSE 8787 8788
ENTRYPOINT ["/app/start.sh"]
CMD ["-addr", ":8787", "-proxy", ":8788"]
