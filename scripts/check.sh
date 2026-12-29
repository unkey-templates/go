#!/usr/bin/env bash
# Run the same checks as CI.
set -euo pipefail
cd "$(dirname "$0")/.."

format_check() {
  local files
  files="$(gofmt -l .)"
  if [ -n "$files" ]; then
    echo "Run gofmt -w on:"
    echo "$files"
    exit 1
  fi
}
lint() {
  format_check
  "${GOLANGCI_LINT:-golangci-lint}" run ./...
}
build() {
  CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags="-w -s" -o bin/stockroom .
}

case "$1" in
  lint) lint ;;
  format) format_check ;;
  typecheck) go vet ./... ;;
  migrate) go run . migrate ;;
  seed) go run . seed "${2:?usage: scripts/check.sh seed <workspace-id>}" ;;
  test) go test -race -count=1 ./... ;;
  build) build ;;
  smoke) go run ./scripts/smoke bin/stockroom ;;
  all|"")
    lint
    go vet ./...
    go test -race -count=1 ./...
    build
    ;;
  *)
    echo "usage: scripts/check.sh [all|lint|format|typecheck|migrate|seed|test|build|smoke]" >&2
    exit 2
    ;;
esac
