#!/usr/bin/env bash
set -euo pipefail

GOOS="${GOOS:-linux}"
GOARCH="${GOARCH:-amd64}"
OUTPUT="${OUTPUT:-dist/oracle-bench}"

if [ ! -f go.sum ]; then
  go mod tidy
fi

mkdir -p "$(dirname "$OUTPUT")"
CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$GOARCH" go build -ldflags="-s -w" -o "$OUTPUT" .
