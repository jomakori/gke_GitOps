#!/usr/bin/env bash
# OpenAgent helm-unittest runner. Usage: .assets/scripts/helm_unittest_openagent.sh [chart-path]
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(git rev-parse --show-toplevel)"
CHART="${1:-services/helm/openagent}"
CHART_DIR="$ROOT/$CHART"

cd "$CHART_DIR"

# Skip when the plugin isn't installed — pre-commit runs on machines without
# it (CI/devbox install it explicitly).
if ! helm plugin list 2>/dev/null | grep -qw unittest; then
  echo "helm-unittest plugin not installed; skipping." >&2
  echo "Install: helm plugin install https://github.com/helm-unittest/helm-unittest.git --version v1.1.2 --verify=false" >&2
  exit 0
fi

# helm-unittest extracts OCI subchart templates into charts/<name>/ but omits
# Chart.yaml, so the leftover dir makes the next run fail to unpack the
# subchart. Clear only the tgz-backed OCI extracts; local subcharts keep dirs.
rm -rf charts/litellm-helm charts/hermes-agent

helm dependency update . >/dev/null

# --skip-schema-validation: the fetched hermes-agent values schema is strict
# (root additionalProperties: false, no `global`) and would reject the key Helm
# injects during parent-value coalescing. helm >= 3.16 exposes the flag, so no
# tgz patching is needed.
# Pass the split values overlays so tests render with the same inputs as ArgoCD.
VALUES_ARGS=()
for f in "$CHART_DIR"/values/*.yaml; do
  [[ -f "$f" ]] || continue
  VALUES_ARGS+=(-v "$f")
done

helm unittest . --skip-schema-validation "${VALUES_ARGS[@]}"
