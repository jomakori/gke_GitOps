#!/usr/bin/env bash
# Render the openagent chart and validate the LiteLLM ConfigMap the way the
# router will actually read it. The checks live in the gitopsctl binary
# (`gitopsctl check litellm-config`); this script only produces the render.
#
# Usage: .assets/scripts/validate_litellm_config.sh [extra helm template args...]
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(git rev-parse --show-toplevel)"
CHART="$ROOT/services/helm/openagent"

# Subchart tarballs are gitignored, but charts/ still EXISTS in a fresh
# checkout because claude-proxy is vendored. Testing for the directory is
# therefore not enough: on a clean CI runner the remote deps (litellm-helm,
# hermes-agent) are missing, helm template renders nothing, and the gate then
# reports "No LiteLLM ConfigMap found". Always resolve deps from Chart.lock --
# it is deterministic, and the cost is one tarball unpack per run.
echo "→ helm dependency build (resolve chart deps from Chart.lock)"
helm dependency build "$CHART" >/dev/null

echo "── Rendering chart: services/helm/openagent"
VALUES_ARGS=()
while IFS= read -r f; do
  VALUES_ARGS+=(-f "$f")
done < <(find "$CHART/values" -maxdepth 1 -name '*.yaml' | sort)
helm template openagent "$CHART" --skip-schema-validation --validate=false \
  ${VALUES_ARGS[@]+"${VALUES_ARGS[@]}"} ${1+"$@"} \
  | "$SCRIPT_DIR/gitopsctl.sh" check litellm-config \
      --rendered - \
      --values "$CHART/values/litellm.yaml"
