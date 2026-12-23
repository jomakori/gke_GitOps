#!/usr/bin/env bash
# Render the MCP manifest from values.yaml and lint it with the gitopsctl
# binary (mcp verify --mode validate). Usage:
#   ./.assets/scripts/validate_mcp_manifest.sh
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(git rev-parse --show-toplevel)"

# Machines without the Go toolchain skip (CI/devbox install it explicitly).
if ! command -v go >/dev/null 2>&1; then
  echo "go toolchain not installed; skipping MCP manifest validation." >&2
  exit 0
fi

CHART="$ROOT/services/helm/openagent"
cd "$CHART"

helm dependency update . >/dev/null

VALUES_ARGS=()
for f in values/*.yaml; do
  VALUES_ARGS+=(-f "$f")
done

helm template . --skip-schema-validation --validate=false "${VALUES_ARGS[@]}" > /tmp/openagent-rendered.yaml
yq '. | select(.kind=="ConfigMap" and .metadata.name=="openagent-mcp-manifest") | .data."mcp-manifest"' /tmp/openagent-rendered.yaml > /tmp/mcp-manifest.json

# Every ${VAR} in the rendered manifest must resolve from a key the verifier
# pod actually receives. Its only env source is the openagent-secrets
# ExternalSecret, so extract that ExternalSecret's explicit spec.data keys and
# let gitopsctl reject any placeholder not declared there (or allowlisted for
# another chart env source).
yq '. | select(.kind=="ExternalSecret" and .metadata.name=="openagent-secrets") | .spec.data[].secretKey' /tmp/openagent-rendered.yaml > /tmp/mcp-env-keys.txt

cd "$SCRIPT_DIR/gitopsctl"
go run ./cmd/gitopsctl mcp verify --manifest /tmp/mcp-manifest.json --env-keys-file /tmp/mcp-env-keys.txt --mode validate
