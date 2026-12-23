#!/usr/bin/env bash
set -euo pipefail

GO_BIN="${GO_BIN:-go}"
if ! command -v "$GO_BIN" >/dev/null 2>&1; then
  if [ -x "$HOME/.local/go/bin/go" ]; then
    GO_BIN="$HOME/.local/go/bin/go"
  else
    echo "go not found in PATH" >&2
    exit 1
  fi
fi

GOOS="$("$GO_BIN" env GOOS)"
GOARCH="$("$GO_BIN" env GOARCH)"
PLUGIN_ID="antigravity-quota-guard"

case "$GOOS" in
  linux)   EXT="so" ;;
  darwin)  EXT="dylib" ;;
  windows) EXT="dll" ;;
  *) echo "unsupported GOOS: $GOOS" >&2; exit 1 ;;
esac

OUT_DIR="dist/${GOOS}/${GOARCH}"
mkdir -p "$OUT_DIR"
OUT_FILE="${OUT_DIR}/${PLUGIN_ID}.${EXT}"

echo "Building ${OUT_FILE} (CGO_ENABLED=1)..."
CGO_ENABLED=1 "$GO_BIN" build -buildmode=c-shared -trimpath -ldflags="-s -w" -o "$OUT_FILE" .

if command -v sha256sum >/dev/null 2>&1; then
  sha256sum "$OUT_FILE" > "${OUT_FILE}.sha256"
fi

echo "Done: ${OUT_FILE}"
