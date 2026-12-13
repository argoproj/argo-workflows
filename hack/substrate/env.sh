#!/usr/bin/env bash
# shellcheck disable=SC2034 # the scripts that source this file use these
# Settings shared by the opt-in Agent Substrate environment scripts in this
# directory (up.sh, smoke.sh, down.sh). The ones set with a default can be
# overridden from the environment. Nothing else in the repository sources this file: `make start`
# and the default e2e profiles neither install nor need Substrate.

# The Substrate release to install. The commit is the one the tag pointed at
# when it was pinned; up.sh refuses a checkout whose HEAD differs, so a moved
# tag is caught. Bump both together.
SUBSTRATE_VERSION="${SUBSTRATE_VERSION:-v1.0.0}"
SUBSTRATE_COMMIT="${SUBSTRATE_COMMIT:-b34fbee742906494b5eb4f1f36987176bf8770a4}"
SUBSTRATE_GIT_URL="${SUBSTRATE_GIT_URL:-https://github.com/agent-substrate/substrate.git}"
# Release images, all tagged SUBSTRATE_VERSION. ate-setup pins each by digest.
SUBSTRATE_IMAGE_REPO="${SUBSTRATE_IMAGE_REPO:-ghcr.io/agent-substrate/substrate}"

# A k3d cluster of its own, so the default dev cluster (k3s-default) is left
# alone. Run the dev stack on it with `make start K3D_CLUSTER_NAME=argo-substrate`.
SUBSTRATE_CLUSTER="${SUBSTRATE_CLUSTER:-argo-substrate}"
SUBSTRATE_CONTEXT="k3d-${SUBSTRATE_CLUSTER}"

# The workflow namespace the e2e tests use, the atespace it maps to, and the
# controller's ServiceAccount, which Substrate sees as one principal (design
# §10.2) and which is granted `editor` in that atespace only.
SUBSTRATE_E2E_NAMESPACE="${SUBSTRATE_E2E_NAMESPACE:-argo}"
SUBSTRATE_ATESPACE="${SUBSTRATE_ATESPACE:-argo-e2e}"
SUBSTRATE_CONTROLLER_SA="${SUBSTRATE_CONTROLLER_SA:-argo}"
SUBSTRATE_PRINCIPAL="system:serviceaccount:${SUBSTRATE_E2E_NAMESPACE}:${SUBSTRATE_CONTROLLER_SA}"

# The gVisor worker pool actors run on, and the label the actors config selects
# it by.
SUBSTRATE_WORKER_NAMESPACE="${SUBSTRATE_WORKER_NAMESPACE:-argo-substrate-workers}"
SUBSTRATE_POOL="${SUBSTRATE_POOL:-argo-e2e}"
SUBSTRATE_POOL_LABEL_KEY="argoproj.io/pool"
SUBSTRATE_POOL_LABEL_VALUE="${SUBSTRATE_POOL_LABEL_VALUE:-e2e}"
SUBSTRATE_POOL_REPLICAS="${SUBSTRATE_POOL_REPLICAS:-2}"

# Where the Substrate checkout, kubectl-ate and the generated controller config
# go. dist/ is git-ignored.
SUBSTRATE_DIR="${SUBSTRATE_DIR:-${REPO_ROOT}/dist/substrate}"
SUBSTRATE_SRC="${SUBSTRATE_DIR}/${SUBSTRATE_VERSION}"
SUBSTRATE_BIN="${SUBSTRATE_DIR}/bin"
# The `actors:` controller config up.sh writes; test-actors-substrate passes
# this path to the suite as E2E_SUBSTRATE_CONFIG.
SUBSTRATE_CONFIG="${SUBSTRATE_DIR}/actors-config.yaml"

# kubectl ate, pinned to our context. Without --token-file it acts as
# ate-setup's bootstrap owner and warns on every call; drop that one warning.
kate() {
  "${SUBSTRATE_BIN}/kubectl-ate" --context "${SUBSTRATE_CONTEXT}" "$@" \
    2> >(grep -v '^Warning: no --token-file given' >&2)
}
