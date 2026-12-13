#!/usr/bin/env bash
# Deletes the cluster `make substrate-up` created, and the volume it gave the
# node (`make substrate-down`). The Substrate source under dist/substrate is
# kept for the next `make substrate-up`.
set -eu -o pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=hack/substrate/env.sh
. "${SCRIPT_DIR}/env.sh"

if k3d cluster list "${SUBSTRATE_CLUSTER}" >/dev/null 2>&1; then
  K3D_CLUSTER_NAME="${SUBSTRATE_CLUSTER}" "${REPO_ROOT}/hack/tilt/k3d-down.sh"
fi
docker volume rm --force "k3d-${SUBSTRATE_CLUSTER}-ate" >/dev/null
rm -f "${SUBSTRATE_CONFIG}"
