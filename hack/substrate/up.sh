#!/usr/bin/env bash
# Brings up a real Agent Substrate for the actor e2e tests (`make substrate-up`).
#
# Opt-in only: nothing in the devcontainer build, `make start` or the default
# e2e profiles runs this. It:
#
#  1. fetches Substrate's source at a pinned release tag (its installer,
#     ate-setup, takes the manifests from the checkout) and checks the commit;
#  2. creates the k3d cluster argo-substrate from k3d.yaml, with the Kubernetes
#     features Substrate needs and the registry `make substrate-executor-image`
#     pushes to, or reuses it;
#  3. installs Substrate's control plane with gVisor only, from the release
#     images, with ate-setup's local (`--kind`) profile, and kubectl-ate;
#  4. creates a gVisor worker pool and the atespace argo-e2e for the argo
#     namespace, and grants the workflow controller's ServiceAccount `editor`
#     there;
#  5. checks that an actor template's first snapshot succeeds.
#
# The workflow controller's configuration is static, in the actors-substrate
# profile. Re-running this at the same release is safe. It installs, and does
# not follow Substrate's upgrade guide, so after a change of the pinned
# release, delete a cluster it made before with `make substrate-down` first.
# Needs docker, k3d, kubectl and Go.
set -eu -o pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=hack/substrate/env.sh
. "${SCRIPT_DIR}/env.sh"

# The workflow namespace the e2e tests use, its atespace, and the controller's
# ServiceAccount, as the actors-substrate profile configures them.
namespace=argo
atespace=argo-e2e
principal=system:serviceaccount:argo:argo
worker_namespace=argo-substrate-workers
pool=argo-e2e

log() { echo "==> $*"; }
fail() { echo "error: $*" >&2; exit 1; }
# kubectl ate as ate-setup's bootstrap owner, which warns on every call.
kate() {
  kubectl-ate --context "${SUBSTRATE_CONTEXT}" "$@" 2> >(grep -v '^Warning: no --token-file given' >&2)
}

started=$(date +%s)

# 1. Substrate source at the pinned tag.
if [ ! -d "${SUBSTRATE_SRC}/.git" ]; then
  log "fetching Substrate ${SUBSTRATE_VERSION} from ${SUBSTRATE_GIT_URL}"
  git clone --quiet --depth 1 --branch "${SUBSTRATE_VERSION}" -c advice.detachedHead=false \
    "${SUBSTRATE_GIT_URL}" "${SUBSTRATE_SRC}"
fi
head_commit=$(git -C "${SUBSTRATE_SRC}" rev-parse HEAD)
if [ "${head_commit}" != "${SUBSTRATE_COMMIT}" ]; then
  fail "${SUBSTRATE_SRC} is at ${head_commit}, but ${SUBSTRATE_VERSION} is pinned to ${SUBSTRATE_COMMIT}; delete the directory and re-run"
fi

# 2. The cluster.
K3D_CLUSTER_NAME="${SUBSTRATE_CLUSTER}" K3D_CONFIG="${SCRIPT_DIR}/k3d.yaml" "${REPO_ROOT}/hack/tilt/k3d-up.sh"
kubectl config use-context "${SUBSTRATE_CONTEXT}" >/dev/null
node="k3d-${SUBSTRATE_CLUSTER}-server-0"
if ! grep -q '^podcertificaterequests\.' <<< "$(kubectl api-resources --api-group=certificates.k8s.io -o name)" ||
  ! docker exec "${node}" grep -q ' /var/lib/ate ' /proc/mounts; then
  fail "cluster ${SUBSTRATE_CLUSTER} was not created from hack/substrate/k3d.yaml. Run 'make substrate-down' and re-run"
fi
# gVisor sandboxes reach other pods through proxy ARP on the node, as in
# Substrate's hack/create-kind-cluster.sh.
docker exec "${node}" sysctl -q -w net.ipv4.conf.all.proxy_arp=1
docker exec "${node}" sysctl -q -e -w net.ipv6.conf.all.proxy_ndp=1

# 3. Substrate's control plane. --kind selects ate-setup's local profile
# (in-cluster object store, PostgreSQL, telemetry, kind-registry) and only
# checks that docker and the kube context exist, so it serves k3d too. gVisor
# only: microVMs need /dev/kvm, which neither Docker Desktop nor GitHub's
# runners provide by default.
log "installing Substrate ${SUBSTRATE_VERSION} (control plane, gVisor)"
(
  cd "${SUBSTRATE_SRC}"
  go run ./cmd/ate-setup --kind --context "${SUBSTRATE_CONTEXT}" --rollout-timeout 300s \
    deploy ate-system \
    --sandbox-classes=gvisor \
    --image-repo "${SUBSTRATE_IMAGE_REPO}" --image-tag "${SUBSTRATE_VERSION}" \
    --credential-provider='{"name":"k8s.io"}' \
    --ingress-allowed-spiffe-ids=spiffe://cluster.local/ns/ate-system/sa/atenet-client
  # Into Go's bin directory, where kubectl finds it as `kubectl ate`.
  go install ./cmd/kubectl-ate
)
# The installer does not wait for the snapshot bucket, and an actor template
# whose golden snapshot fails to upload stays failed.
kubectl -n ate-system wait --for=condition=complete job/rustfs-bucket-init --timeout=300s

# 4. Worker pool, namespace, atespace and access.
worker_image="${SUBSTRATE_IMAGE_REPO}/ateworker-gvisor:${SUBSTRATE_VERSION}"
worker_digest=$(docker buildx imagetools inspect "${worker_image}" --format '{{.Manifest.Digest}}')
log "creating worker pool ${worker_namespace}/${pool}"
kubectl apply -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: ${worker_namespace}
---
apiVersion: ate.dev/v1
kind: WorkerPool
metadata:
  name: ${pool}
  namespace: ${worker_namespace}
spec:
  replicas: 2
  workerImage: ${worker_image%:*}@${worker_digest}
  sandboxClasses:
  - name: gvisor
  template:
    # One actor per worker; these size the worker pod and cap each actor.
    # The worker keeps some memory for itself, so it has more than the
    # default actor size of actors.limits (1 CPU, 1Gi): with exactly 1Gi no
    # worker has room for an actor.
    resources:
      limits:
        cpu: "1"
        memory: 1536Mi
      requests:
        cpu: 250m
        memory: 1536Mi
EOF
# ate-controller creates the pool's Deployment shortly after the WorkerPool.
for _ in $(seq 1 30); do
  kubectl -n "${worker_namespace}" get deployment "${pool}" >/dev/null 2>&1 && break
  sleep 2
done
kubectl -n "${worker_namespace}" rollout status deployment "${pool}" --timeout=300s

# The controller dials ate-api-server from its namespace, which Substrate's
# NetworkPolicy admits only with this label.
kubectl create namespace "${namespace}" --dry-run=client -o yaml | kubectl apply -f -
kubectl label namespace "${namespace}" ate.dev/api-access=true --overwrite

log "mapping namespace ${namespace} to atespace ${atespace}"
if ! kate get atespace "${atespace}" >/dev/null 2>&1; then
  kate create atespace "${atespace}"
fi
# `get access-policy` exits 0 and says so when there is none.
policy=$(kate get access-policy -a "${atespace}" -o yaml)
if grep -q '^bindings:' <<< "${policy}"; then
  grep -q "user:${principal}\$" <<< "${policy}" ||
    fail "atespace ${atespace} has an access policy without ${principal}; fix it with 'kubectl ate update access-policy' or run 'make substrate-down'"
else
  kate create access-policy -a "${atespace}" -f - <<EOF
metadata:
  name: default
bindings:
- role: editor
  members:
  - user:${principal}
EOF
fi

# The credential provider resolves an egress rule's Secret only for the
# namespaces its policy lets the atespace read.
log "letting atespace ${atespace} read Secrets in namespace ${namespace}"
ns_policy=$(kubectl -n ate-system get configmap k8s-credential-provider-namespace-policy -o jsonpath='{.data.namespace-policy\.yaml}')
if ! grep -q "atespace: ${atespace}\$" <<< "${ns_policy}"; then
  grep -q '^policies: \[\]$' <<< "${ns_policy}" ||
    fail "the credential provider's namespace policy has other atespaces; add ${atespace} to ate-system/k8s-credential-provider-namespace-policy by hand"
  kubectl -n ate-system create configmap k8s-credential-provider-namespace-policy --dry-run=client -o yaml \
    --from-literal=namespace-policy.yaml="policies:
- atespace: ${atespace}
  allowedNamespaces:
  - ${namespace}
" | kubectl apply -f -
  kubectl -n ate-system rollout restart deployment k8s-credential-provider
  kubectl -n ate-system rollout status deployment k8s-credential-provider --timeout=120s
fi

# 5. An actor template's first (golden) snapshot, which shows that gVisor
# runs and snapshots upload.
template=up-check
log "checking that actor template ${atespace}/${template} snapshots"
kate delete actor-template "${template}" -a "${atespace}" >/dev/null 2>&1 || true
kate create actor-template -f - >/dev/null <<EOF
metadata:
  atespace: ${atespace}
  name: ${template}
containers:
- name: main
  image: docker.io/library/busybox:1.37.0@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec
  command: [sh, -c, "mkdir -p /www && echo ok > /www/index.html && exec httpd -f -p 80 -h /www"]
  wakeupProbe:
    httpGet:
      path: /
      port: 80
resources:
  limits:
    cpuMillicores: 500
    memoryBytes: 268435456
EOF
status=
for _ in $(seq 1 60); do
  status=$(kate get actor-template "${template}" -a "${atespace}" -o yaml)
  if grep -q -e 'goldenTag:' -e 'errorMessage:' <<< "${status}"; then
    break
  fi
  sleep 2
done
kate delete actor-template "${template}" -a "${atespace}" >/dev/null
grep -q 'goldenTag:' <<< "${status}" || { echo "${status}" >&2; fail "the template's golden snapshot failed or took over 120s"; }

log "Substrate ${SUBSTRATE_VERSION} is up on ${SUBSTRATE_CONTEXT} in $(( $(date +%s) - started ))s"
