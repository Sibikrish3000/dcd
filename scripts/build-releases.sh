#!/bin/bash
# Build dcd binaries for all platforms
# Usage: ./scripts/build-releases.sh [version]
# Example: ./scripts/build-releases.sh v0.1.0

set -e

VERSION="${1:-dev}"
OUTPUT_DIR="dist"

# Platform configurations: os:arch
#
# Every entry must appear in `go tool dist list` — that command, not
# guesswork, is the authority. darwin:386 is deliberately absent: Apple
# dropped 32-bit and Go removed the target in 1.15, so it would fail here
# while looking like a legitimate omission bug to whoever reads this next.
PLATFORMS=(
  "linux:amd64"
  "linux:arm64"
  "linux:386"
  "darwin:amd64"
  "darwin:arm64"
  "windows:amd64"
  "windows:386"
)

mkdir -p "$OUTPUT_DIR"

echo "Building dcd $VERSION for all platforms..."
echo "Output directory: $OUTPUT_DIR"
echo

for platform in "${PLATFORMS[@]}"; do
  IFS=: read -r OS ARCH <<< "$platform"

  # .exe belongs at the END of the filename, not in the middle. Windows keys
  # executability off the trailing extension, so dcd.exe-v1-windows-amd64 is a
  # file Windows refuses to run until the user renames it — and the archive
  # hint below globs dist/dcd-* , which would skip every dcd.exe-* file
  # silently. Both bugs disappear by suffixing rather than prefixing.
  EXT=""
  [ "$OS" = "windows" ] && EXT=".exe"

  OUTPUT="${OUTPUT_DIR}/dcd-${VERSION}-${OS}-${ARCH}${EXT}"

  echo "Building $OS/$ARCH -> $OUTPUT"

  GOOS="$OS" GOARCH="$ARCH" CGO_ENABLED=0 go build \
    -ldflags="-s -w -X github.com/sibikrish3000/dcd/internal/cli.Version=${VERSION}" \
    -o "$OUTPUT" \
    ./cmd/dcd

  # Verify the binary was built
  if [ ! -f "$OUTPUT" ]; then
    echo "ERROR: Build failed for $OS/$ARCH"
    exit 1
  fi

  # Show file size
  size=$(du -h "$OUTPUT" | cut -f1)
  echo "  ✓ Built ($size)"
done

echo
echo "All binaries built successfully in $OUTPUT_DIR"
echo
echo "To create release archives:"
echo "  for f in dist/dcd-*; do"
echo "    if [[ \$f == *windows* ]]; then"
echo "      zip \${f}.zip \$f README.md LICENSE"
echo "    else"
echo "      tar czf \${f}.tar.gz \$f README.md LICENSE"
echo "    fi"
echo "  done"
