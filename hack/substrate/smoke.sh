#!/usr/bin/env bash
# Checks the environment `make substrate-up` built (`make substrate-smoke`):
# acting as the workflow controller's principal, it creates an actor template
# from a busybox image, waits for its golden snapshot, creates and resumes an
# actor, fetches a page from it, suspends it to storage, and deletes it all.
# A pass shows that gVisor runs, snapshots upload, and the controller's
# `editor` grant is enough for the calls the actors driver makes.
set -eu -o pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=hack/substrate/env.sh
. "${SCRIPT_DIR}/env.sh"

log() { echo "==> $* ($(( $(date +%s) - started ))s)"; }
fail() { echo "error: $*" >&2; exit 1; }
started=$(date +%s)

[ -x "${SUBSTRATE_BIN}/kubectl-ate" ] || fail "run 'make substrate-up' first"

template=smoke-busybox
actor="smoke-$(date +%s)"
work=$(mktemp -d)
proxy_pid=
cleanup() {
  [ -n "${proxy_pid}" ] && kill "${proxy_pid}" 2>/dev/null || true
  as_controller delete actor "${actor}" -a "${SUBSTRATE_ATESPACE}" >/dev/null 2>&1 || true
  as_controller delete actor-template "${template}" -a "${SUBSTRATE_ATESPACE}" >/dev/null 2>&1 || true
  rm -rf "${work}"
}
trap cleanup EXIT

# The token the controller's projected volume would hold.
kubectl --context "${SUBSTRATE_CONTEXT}" -n "${SUBSTRATE_E2E_NAMESPACE}" create serviceaccount "${SUBSTRATE_CONTROLLER_SA}" \
  --dry-run=client -o yaml | kubectl --context "${SUBSTRATE_CONTEXT}" apply -f - >/dev/null
kubectl --context "${SUBSTRATE_CONTEXT}" -n "${SUBSTRATE_E2E_NAMESPACE}" create token "${SUBSTRATE_CONTROLLER_SA}" \
  --audience api.ate-system.svc --duration 1h > "${work}/token"
as_controller() { kate --token-file "${work}/token" "$@"; }

# A trivial image pinned by digest, as Substrate requires.
cat > "${work}/template.yaml" <<EOF
metadata:
  atespace: ${SUBSTRATE_ATESPACE}
  name: ${template}
workerSelector:
  matchLabels:
    ${SUBSTRATE_POOL_LABEL_KEY}: ${SUBSTRATE_POOL_LABEL_VALUE}
containers:
- name: main
  image: docker.io/library/busybox:1.37.0@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec
  command: [sh, -c, "mkdir -p /www && echo hello from an actor > /www/index.html && exec httpd -f -p 80 -h /www"]
  wakeupProbe:
    httpGet:
      path: /
      port: 80
resources:
  limits:
    cpuMillicores: 500
    memoryBytes: 268435456
EOF

log "creating actor template ${SUBSTRATE_ATESPACE}/${template} as ${SUBSTRATE_PRINCIPAL}"
as_controller delete actor-template "${template}" -a "${SUBSTRATE_ATESPACE}" >/dev/null 2>&1 || true
as_controller create actor-template -f "${work}/template.yaml" >/dev/null
for _ in $(seq 1 60); do
  status=$(as_controller get actor-template "${template}" -a "${SUBSTRATE_ATESPACE}" -o yaml)
  if grep -q 'errorMessage:' <<< "${status}"; then
    echo "${status}" >&2
    fail "the golden snapshot failed"
  fi
  grep -q 'goldenTag:' <<< "${status}" && break
  sleep 2
done
grep -q 'goldenTag:' <<< "${status}" || fail "no golden snapshot after 120s"
log "golden snapshot ready"

as_controller create actor "${actor}" --template "${template}" -a "${SUBSTRATE_ATESPACE}" >/dev/null
log "created actor ${actor}"
as_controller resume actor "${actor}" -a "${SUBSTRATE_ATESPACE}" >/dev/null
grep -q ACTOR_STATE_RUNNING <<< "$(as_controller get actor "${actor}" -a "${SUBSTRATE_ATESPACE}")" ||
  fail "actor ${actor} is not running: $(as_controller get actor "${actor}" -a "${SUBSTRATE_ATESPACE}")"
log "actor running"

# Through atenet-router, as an ingress client (ate-client's identity).
# The binary itself, not the kate function, so that $! is the proxy and
# killing it frees the port. A free port, picked by the kernel.
port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
"${SUBSTRATE_BIN}/kubectl-ate" --context "${SUBSTRATE_CONTEXT}" proxy actor "${actor}" "${port}:80" \
  -a "${SUBSTRATE_ATESPACE}" > "${work}/proxy.log" 2>&1 &
proxy_pid=$!
body=
for _ in $(seq 1 30); do
  body=$(curl -fsS "http://127.0.0.1:${port}/" 2>/dev/null) && break
  sleep 1
done
[ "${body}" = "hello from an actor" ] || { cat "${work}/proxy.log" >&2; fail "unexpected reply from the actor: '${body}'"; }
log "actor replied: ${body}"
kill "${proxy_pid}"
proxy_pid=

as_controller suspend actor "${actor}" -a "${SUBSTRATE_ATESPACE}" --mode=sync >/dev/null
grep -q ACTOR_STATE_SUSPENDED <<< "$(as_controller get actor "${actor}" -a "${SUBSTRATE_ATESPACE}")" || fail "actor ${actor} did not suspend"
log "actor suspended to storage"

as_controller delete actor "${actor}" -a "${SUBSTRATE_ATESPACE}" >/dev/null
as_controller delete actor-template "${template}" -a "${SUBSTRATE_ATESPACE}" >/dev/null
log "smoke test passed"
