#!/usr/bin/env bash
# BRTEX cross-platform release builder.
#
# The default mode builds one target and embeds the already-exported frontend.
# `./build.sh --release` builds and packages all supported desktop/server targets.
#
# Environment variables:
#   BRTEX_TARGET_OS=linux             One target OS in single-target mode.
#   BRTEX_TARGET_ARCH=amd64           One target arch in single-target mode.
#   BRTEX_TARGETS=linux/amd64,...     Comma-separated targets for multi-target mode.
#   BRTEX_BUILD_VERSION=v0.3.3        Version embedded in the binary and archive name.
#   BRTEX_OUTPUT=/path/to/brtex       Explicit binary path in single-target mode.
#   BRTEX_OUTPUT_DIR=dist             Directory for default binary paths.
#   BRTEX_PACKAGE=1                   Create a zip archive for each target.
#   BRTEX_PACKAGE_DIR=dist            Directory for release archives.
#   BRTEX_COMPRESS=off                UPX mode: off, auto, or required.
#   BRTEX_UPX_ARGS="--best --lzma"    Arguments passed to UPX.
#   BRTEX_SKIP_FRONTEND=1             Reuse server/webui/dist (for CI artifact builds).
#   BRTEX_SKIP_NPM_CI=1               Skip npm ci while rebuilding the frontend.
#   BRTEX_GOSUMDB=sum.golang.org      Go checksum database.
set -euo pipefail

cd "$(cd "$(dirname "$0")" && pwd)"

info() { printf '\033[36m[*]\033[0m %s\n' "$*"; }
ok() { printf '\033[32m[+]\033[0m %s\n' "$*"; }
warn() { printf '\033[33m[!]\033[0m %s\n' "$*" >&2; }
die() { printf '\033[31m[x]\033[0m %s\n' "$*" >&2; exit 1; }

usage() {
  cat <<'EOF'
Usage:
  ./build.sh                         Build for the current OS and architecture
  ./build.sh --target linux/amd64   Build a single specified target
  ./build.sh --release               Build and package all supported targets

Options:
  --release              Build amd64/arm64 targets for Linux, macOS and Windows, and generate zips
  --target OS/ARCH       Set a single target, e.g. windows/amd64
  --upx                  Force UPX compression of the binary (may affect compatibility on some Linux environments)
  --no-compress          Do not use UPX; only apply Go linker trimming and zip compression
  --help                 Show help

The multi-target list can be overridden via BRTEX_TARGETS, e.g.:
  BRTEX_TARGETS=linux/amd64,windows/amd64 ./build.sh --release
EOF
}

RELEASE_TARGETS_DEFAULT="linux/amd64,linux/arm64,darwin/amd64,darwin/arm64,windows/amd64"
BRTEX_RELEASE="${BRTEX_RELEASE:-0}"
BRTEX_COMPRESS="${BRTEX_COMPRESS:-off}"
BRTEX_PACKAGE="${BRTEX_PACKAGE:-0}"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --release)
      BRTEX_RELEASE=1
      BRTEX_PACKAGE=1
      shift
      ;;
    --target)
      [ "$#" -ge 2 ] || die "--target requires an OS/ARCH argument"
      target_arg="$2"
      case "$target_arg" in
        */*)
          BRTEX_TARGET_OS="${target_arg%%/*}"
          BRTEX_TARGET_ARCH="${target_arg##*/}"
          BRTEX_TARGETS="$target_arg"
          ;;
        *) die "target must be OS/ARCH, e.g. linux/amd64" ;;
      esac
      shift 2
      ;;
    --no-compress)
      BRTEX_COMPRESS=0
      shift
      ;;
    --upx)
      BRTEX_COMPRESS=required
      shift
      ;;
    --help|-h)
      usage
      exit 0
      ;;
    *) die "unknown argument: $1 (use --help for usage)" ;;
  esac
done

command -v go >/dev/null 2>&1 || die "Go not found (this project requires Go 1.26 or later)"

BRTEX_GOSUMDB="${BRTEX_GOSUMDB:-sum.golang.org}"
if [ -z "${BRTEX_BUILD_VERSION:-}" ]; then
  if command -v git >/dev/null 2>&1 && git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    BRTEX_BUILD_VERSION="$(git describe --tags --always --dirty)"
  else
    BRTEX_BUILD_VERSION="dev"
  fi
fi
# Release tags are commonly passed as v0.3.3; keep the binary version consistent.
BRTEX_BUILD_VERSION="${BRTEX_BUILD_VERSION#v}"
BRTEX_OUTPUT_DIR="${BRTEX_OUTPUT_DIR:-dist}"
BRTEX_PACKAGE_DIR="${BRTEX_PACKAGE_DIR:-$BRTEX_OUTPUT_DIR}"
BRTEX_UPX_ARGS="${BRTEX_UPX_ARGS:---best --lzma}"

if [ "${BRTEX_RELEASE}" = "1" ]; then
  BRTEX_TARGETS="${BRTEX_TARGETS:-$RELEASE_TARGETS_DEFAULT}"
else
  BRTEX_TARGET_OS="${BRTEX_TARGET_OS:-$(GOSUMDB="$BRTEX_GOSUMDB" go env GOOS)}"
  BRTEX_TARGET_ARCH="${BRTEX_TARGET_ARCH:-$(GOSUMDB="$BRTEX_GOSUMDB" go env GOARCH)}"
  BRTEX_TARGETS="${BRTEX_TARGETS:-${BRTEX_TARGET_OS}/${BRTEX_TARGET_ARCH}}"
fi

if [ "${BRTEX_SKIP_FRONTEND:-0}" = "1" ]; then
  [ -d server/webui/dist ] || die "BRTEX_SKIP_FRONTEND=1 but server/webui/dist does not exist"
else
  command -v npm >/dev/null 2>&1 || die "npm not found (the static frontend build needs Node.js/npm)"
  command -v rsync >/dev/null 2>&1 || die "rsync not found"
  info "Building static frontend assets"
  if [ "${BRTEX_SKIP_NPM_CI:-0}" != "1" ]; then
    (cd web && npm ci)
  fi
  (cd web && npm run build:static)
  info "Syncing frontend assets to server/webui/dist"
  mkdir -p server/webui/dist
  rsync -a --delete web/out/ server/webui/dist/
fi

compress_binary() {
  binary="$1"
  goos="$2"
  case "$BRTEX_COMPRESS" in
    0|off|false|none)
      info "Skipping UPX: $binary"
      return 0
      ;;
    auto|required|true|1) ;;
    *) die "BRTEX_COMPRESS must be off, auto or required" ;;
  esac

  if ! command -v upx >/dev/null 2>&1; then
    if [ "$BRTEX_COMPRESS" = "required" ]; then
      die "BRTEX_COMPRESS=required but upx was not found"
    fi
    warn "upx not found, keeping the linker-compressed result: $binary"
    return 0
  fi

  before=$(wc -c < "$binary" | tr -d ' ')
  upx_args="$BRTEX_UPX_ARGS"
  [ "$goos" = "darwin" ] && upx_args="$upx_args --force-macos"
  # shellcheck disable=SC2086
  if ! upx $upx_args -- "$binary"; then
    if [ "$BRTEX_COMPRESS" = "required" ]; then
      die "UPX compression failed: $binary"
    fi
    warn "UPX does not support this target format, keeping the uncompressed binary: $binary"
    return 0
  fi
  after=$(wc -c < "$binary" | tr -d ' ')
  ok "UPX compression done: $binary (${before} -> ${after} bytes)"
}

package_binary() {
  binary="$1"
  goos="$2"
  goarch="$3"
  package_name="brtex-${BRTEX_BUILD_VERSION}-${goos}-${goarch}"
  package_root="${BRTEX_PACKAGE_DIR}/${package_name}"
  archive="${BRTEX_PACKAGE_DIR}/${package_name}.zip"

  command -v zip >/dev/null 2>&1 || die "packaging requires zip"
  rm -rf "$package_root" "$archive"
  mkdir -p "$package_root"
  cp "$binary" "$package_root/"
  # The supervisor launch script is the official entry point: the one-click update in the UI
  # relies on it to relaunch the process after it exits — running the brtex binary directly would
  # leave it unable to restart after an update. Ship only the matching one for each target OS.
  if [ "$goos" = "windows" ]; then
    cp start.bat "$package_root/"
  else
    cp start.sh "$package_root/"
    chmod +x "$package_root/start.sh"
  fi
  cp -R skills "$package_root/"
  cp config.example.json "$package_root/"
  if [ -f README.md ]; then cp README.md "$package_root/"; fi
  (cd "$BRTEX_PACKAGE_DIR" && zip -q -r -9 "$(basename "$archive")" "$(basename "$package_root")")
  rm -rf "$package_root"
  ok "Release archive: $archive"
}

build_target() {
  target="$1"
  case "$target" in
    */*) ;;
    *) die "invalid target: $target (must be OS/ARCH)" ;;
  esac
  goos="${target%%/*}"
  goarch="${target##*/}"
  case "$goos" in
    linux|darwin|windows) ;;
    *) die "unsupported OS: $goos (supported: linux, darwin, windows)" ;;
  esac

  binary_name="brtex"
  [ "$goos" = "windows" ] && binary_name="brtex.exe"
  if [ -n "${BRTEX_OUTPUT:-}" ] && [ "$BRTEX_RELEASE" != "1" ]; then
    output="$BRTEX_OUTPUT"
  else
    output="${BRTEX_OUTPUT_DIR}/brtex-${goos}-${goarch}/${binary_name}"
  fi
  mkdir -p "$(dirname "$output")"

  info "Building ${goos}/${goarch}, version ${BRTEX_BUILD_VERSION}"
  GOSUMDB="$BRTEX_GOSUMDB" \
  CGO_ENABLED=0 \
  GOOS="$goos" \
  GOARCH="$goarch" \
  go build \
    -tags embedui \
    -trimpath \
    -ldflags "-s -w -buildid= -X main.version=${BRTEX_BUILD_VERSION}" \
    -o "$output" \
    ./cmd/brtex

  compress_binary "$output" "$goos"
  if command -v file >/dev/null 2>&1; then file "$output"; fi
  if [ "$BRTEX_PACKAGE" = "1" ]; then package_binary "$output" "$goos" "$goarch"; fi
  ok "Build complete: $output"
}

write_checksums() {
  [ "$BRTEX_PACKAGE" = "1" ] || return 0
  checksum_file="$BRTEX_PACKAGE_DIR/SHA256SUMS"
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$BRTEX_PACKAGE_DIR" && for archive in *.zip; do sha256sum "$archive"; done > "$(basename "$checksum_file")")
  elif command -v shasum >/dev/null 2>&1; then
    (cd "$BRTEX_PACKAGE_DIR" && for archive in *.zip; do shasum -a 256 "$archive"; done > "$(basename "$checksum_file")")
  else
    warn "neither sha256sum nor shasum found, skipping SHA256SUMS"
    return 0
  fi
  ok "Checksum file: $checksum_file"
}

mkdir -p "$BRTEX_OUTPUT_DIR"
if [ "$BRTEX_PACKAGE" = "1" ]; then mkdir -p "$BRTEX_PACKAGE_DIR"; fi

old_ifs="$IFS"
IFS=','
read -r -a targets <<< "$BRTEX_TARGETS"
IFS="$old_ifs"
[ "${#targets[@]}" -gt 0 ] || die "BRTEX_TARGETS must not be empty"
for target in "${targets[@]}"; do
  target="${target//[[:space:]]/}"
  [ -n "$target" ] || continue
  build_target "$target"
done

if [ "$BRTEX_PACKAGE" = "1" ]; then
  write_checksums
  info "Release packages written to: $BRTEX_PACKAGE_DIR"
fi
