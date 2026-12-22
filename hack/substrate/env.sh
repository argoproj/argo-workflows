#!/usr/bin/env bash
# shellcheck disable=SC2034 # the scripts that source this file use these
# Settings shared by up.sh and down.sh. Nothing else sources this file: `make
# start` and the default e2e profiles neither install nor need Agent Substrate.

# The Substrate release to install. The commit is the one the tag pointed at
# when it was pinned; up.sh refuses a checkout whose HEAD differs, so a moved
# tag is caught. Bump both together, and with them the copy of Substrate's
# control API in workflow/actors/substrate/ateapi, whose doc.go names the same
# tag and commit.
SUBSTRATE_VERSION=v1.1.0
SUBSTRATE_COMMIT=16a64bfcacc70d0c151d3a4be810fe87632f34a5
SUBSTRATE_GIT_URL=https://github.com/agent-substrate/substrate.git
# Release images, all tagged SUBSTRATE_VERSION. ate-setup pins each by digest.
SUBSTRATE_IMAGE_REPO=ghcr.io/agent-substrate/substrate

# A k3d cluster of its own, created from k3d.yaml, so the default dev cluster
# is left alone.
SUBSTRATE_CLUSTER=argo-substrate
SUBSTRATE_CONTEXT="k3d-${SUBSTRATE_CLUSTER}"

# Where the Substrate checkout goes. dist/ is git-ignored.
SUBSTRATE_SRC="${REPO_ROOT}/dist/substrate/${SUBSTRATE_VERSION}"
