#!/usr/bin/env bash
# Builds the release archives into dist/: one per OS/architecture, plus
# SHA256SUMS. Used by .github/workflows/release.yml; also runs locally:
#
#   scripts/release-build.sh v0.1.0
set -euo pipefail

version=${1:?usage: scripts/release-build.sh <version, e.g. v0.1.0>}
targets=(
  linux/amd64
  linux/arm64
  darwin/amd64
  darwin/arm64
  windows/amd64
  windows/arm64
)

cd "$(dirname "$0")/.."
rm -rf dist
mkdir -p dist

build_target() {
  local target=$1
  local goos=${target%/*}
  local goarch=${target#*/}
  local name="denco_${version}_${goos}_${goarch}"
  local exe=denco
  if [ "$goos" = windows ]; then
    exe=denco.exe
  fi

  echo "== $name"
  mkdir -p "dist/$name"
  # Static, reproducible binaries: no cgo, no local paths, no debug info.
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build -trimpath \
    -ldflags "-s -w -X github.com/7Eshaan/Denco/internal/version.Tag=$version" \
    -o "dist/$name/$exe" ./cmd/denco
  cp README.md LICENSE* "dist/$name/" 2>/dev/null || true

  (
    cd dist
    if [ "$goos" = windows ]; then
      zip -qr "$name.zip" "$name"
    else
      tar -czf "$name.tar.gz" "$name"
    fi
    rm -rf "$name"
  )
}

pids=()
for target in "${targets[@]}"; do
  build_target "$target" &
  pids+=("$!")
done

failed=0
for pid in "${pids[@]}"; do
  if ! wait "$pid"; then
    failed=1
  fi
done
if [ "$failed" -ne 0 ]; then
  exit 1
fi

cd dist
# Deterministic sorted file list across platforms.
LC_ALL=C
export LC_ALL
if command -v sha256sum >/dev/null; then
  sha256sum -- *.tar.gz *.zip > SHA256SUMS
else
  shasum -a 256 -- *.tar.gz *.zip > SHA256SUMS # macOS
fi
cat SHA256SUMS
