#!/usr/bin/env bash
# Single entry point for the gates implemented in the gitopsctl binary, so hooks
# and CI stop each inventing their own way to build and invoke it.
#
#   .assets/scripts/gitopsctl.sh check duplicate-keys
#   .assets/scripts/gitopsctl.sh check workload-policy --strict /tmp/rendered
#
# The binary is built once per invocation and then run from the CALLER's working
# directory, so relative paths on the command line mean what the caller expects.
# Repo-relative defaults are resolved by the binary itself (it walks up to the
# .pre-commit-config.yaml marker).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Machines without the Go toolchain skip (CI/devbox install it explicitly).
if ! command -v go >/dev/null 2>&1; then
  echo "go toolchain not installed; skipping gitopsctl gate." >&2
  exit 0
fi

BIN="$(mktemp -d)/gitopsctl"
trap 'rm -rf "$(dirname "$BIN")"' EXIT
(cd "$SCRIPT_DIR/gitopsctl" && go build -o "$BIN" ./cmd/gitopsctl)
# Not `exec`: the EXIT trap has to delete the temp binary, and exec skips traps.
"$BIN" "$@"
