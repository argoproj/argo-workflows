#!/usr/bin/env bash
# Brings up a real Agent Substrate for the actor e2e tests (`make substrate-up`).
#
# Opt-in only: nothing in the devcontainer build, `make start` or the default
# e2e profiles runs this. It:
#
#  1. fetches Substrate's source at a pinned release tag (its installer,
#     ate-setup, takes the manifests from the checkout) and checks the commit;
#  2. creates a dedicated k3d cluster with the Kubernetes features Substrate
#     needs (ClusterTrustBundle, PodCertificateRequest), or reuses it;
#  3. installs Substrate's control plane with gVisor only, from the release
#     images, with ate-setup's local (`--kind`) profile;
#  4. creates a gVisor worker pool, an atespace for the e2e namespace, and
#     grants the workflow controller's ServiceAccount `editor` there;
#  5. writes the `actors:` workflow-controller config to
#     dist/substrate/actors-config.yaml and prints it.
#
# Re-running it at the same release is safe. It installs, and does not follow
# Substrate's upgrade guide, so after a change of the pinned release, delete a
# cluster it made before with `make substrate-down` first. Needs docker, k3d,
# kubectl and Go. Tear down with `make substrate-down`.
set -eu -o pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=hack/substrate/env.sh
. "${SCRIPT_DIR}/env.sh"

log() { echo "==> $*"; }
fail() { echo "error: $*" >&2; exit 1; }

started=$(date +%s)

# 1. Substrate source at the pinned tag.
if [ -d "${SUBSTRATE_SRC}/.git" ]; then
  log "using Substrate ${SUBSTRATE_VERSION} source in ${SUBSTRATE_SRC}"
else
  log "fetching Substrate ${SUBSTRATE_VERSION} from ${SUBSTRATE_GIT_URL}"
  mkdir -p "${SUBSTRATE_DIR}"
  git clone --quiet --depth 1 --branch "${SUBSTRATE_VERSION}" -c advice.detachedHead=false \
    "${SUBSTRATE_GIT_URL}" "${SUBSTRATE_SRC}"
fi
head_commit=$(git -C "${SUBSTRATE_SRC}" rev-parse HEAD)
if [ "${head_commit}" != "${SUBSTRATE_COMMIT}" ]; then
  fail "${SUBSTRATE_SRC} is at ${head_commit}, but ${SUBSTRATE_VERSION} is pinned to ${SUBSTRATE_COMMIT}; delete the directory and re-run"
fi

# 2. The cluster. Substrate's pod identities need ClusterTrustBundle and
# PodCertificateRequest (the same gates Substrate's own kind config sets). Its
# node agent, atelet, mounts each actor's root filesystem as an overlay under
# /var/lib/ate, and overlayfs refuses an upper directory on overlayfs, which is
# what the k3d node's own filesystem is; a Docker volume gives it a real one.
gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true
K3D_EXTRA_ARGS="--k3s-arg=--kube-apiserver-arg=feature-gates=${gates}@server:0
--k3s-arg=--kube-apiserver-arg=runtime-config=certificates.k8s.io/v1beta1=true@server:0
--k3s-arg=--kube-controller-manager-arg=feature-gates=${gates}@server:0
--k3s-arg=--kubelet-arg=feature-gates=${gates}@server:0
--volume=k3d-${SUBSTRATE_CLUSTER}-ate:/var/lib/ate@server:0" \
  K3D_CLUSTER_NAME="${SUBSTRATE_CLUSTER}" "${REPO_ROOT}/hack/tilt/k3d-up.sh"

kubectl config use-context "${SUBSTRATE_CONTEXT}" >/dev/null
if ! grep -q '^podcertificaterequests\.' <<< "$(kubectl api-resources --api-group=certificates.k8s.io -o name)"; then
  fail "cluster ${SUBSTRATE_CLUSTER} does not serve PodCertificateRequest; it was not created by this script. Run 'make substrate-down' and re-run"
fi

nodes=$(docker ps --filter "label=k3d.cluster=${SUBSTRATE_CLUSTER}" --filter "label=k3d.role=server" --format '{{.Names}}')
for node in ${nodes}; do
  if ! docker exec "${node}" grep -q ' /var/lib/ate ' /proc/mounts; then
    fail "${node} has no volume at /var/lib/ate; it was not created by this script. Run 'make substrate-down' and re-run"
  fi
  # gVisor sandboxes reach other pods through proxy ARP on the node, as in
  # Substrate's hack/create-kind-cluster.sh.
  docker exec "${node}" sysctl -q -w net.ipv4.conf.all.proxy_arp=1
  docker exec "${node}" sysctl -q -e -w net.ipv6.conf.all.proxy_ndp=1
done

# 3. Substrate's control plane. --kind selects ate-setup's local profile
# (in-cluster object store, PostgreSQL, telemetry) and only checks that docker
# and the kube context exist, so it serves k3d too. gVisor only: microVMs need
# /dev/kvm, which neither Docker Desktop nor GitHub's runners provide by default.
log "installing Substrate ${SUBSTRATE_VERSION} (control plane, gVisor)"
(
  cd "${SUBSTRATE_SRC}"
  go run ./cmd/ate-setup --kind --context "${SUBSTRATE_CONTEXT}" --rollout-timeout 300s \
    deploy ate-system \
    --sandbox-classes=gvisor \
    --image-repo "${SUBSTRATE_IMAGE_REPO}" --image-tag "${SUBSTRATE_VERSION}" \
    --credential-provider='{"name":"k8s.io"}' \
    --ingress-allowed-spiffe-ids=spiffe://cluster.local/ns/ate-system/sa/atenet-client
  go build -o "${SUBSTRATE_BIN}/kubectl-ate" ./cmd/kubectl-ate
)
# The installer does not wait for the snapshot bucket, and an actor template
# whose golden snapshot fails to upload stays failed.
kubectl -n ate-system wait --for=condition=complete job/rustfs-bucket-init --timeout=300s

# 4. Worker pool, namespace, atespace and access.
worker_image="${SUBSTRATE_IMAGE_REPO}/ateworker-gvisor:${SUBSTRATE_VERSION}"
worker_digest=$(docker buildx imagetools inspect "${worker_image}" --format '{{.Manifest.Digest}}')
log "creating worker pool ${SUBSTRATE_WORKER_NAMESPACE}/${SUBSTRATE_POOL}"
kubectl apply -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: ${SUBSTRATE_WORKER_NAMESPACE}
---
apiVersion: ate.dev/v1
kind: WorkerPool
metadata:
  name: ${SUBSTRATE_POOL}
  namespace: ${SUBSTRATE_WORKER_NAMESPACE}
  labels:
    ${SUBSTRATE_POOL_LABEL_KEY}: ${SUBSTRATE_POOL_LABEL_VALUE}
spec:
  replicas: ${SUBSTRATE_POOL_REPLICAS}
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
  kubectl -n "${SUBSTRATE_WORKER_NAMESPACE}" get deployment "${SUBSTRATE_POOL}" >/dev/null 2>&1 && break
  sleep 2
done
kubectl -n "${SUBSTRATE_WORKER_NAMESPACE}" rollout status deployment "${SUBSTRATE_POOL}" --timeout=300s

# The controller dials ate-api-server from its namespace, which Substrate's
# NetworkPolicy admits only with this label.
kubectl create namespace "${SUBSTRATE_E2E_NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
kubectl label namespace "${SUBSTRATE_E2E_NAMESPACE}" ate.dev/api-access=true --overwrite

# kubectl ate acts as ate-setup's bootstrap owner (ate-client) here.
log "mapping namespace ${SUBSTRATE_E2E_NAMESPACE} to atespace ${SUBSTRATE_ATESPACE}"
if ! kate get atespace "${SUBSTRATE_ATESPACE}" >/dev/null 2>&1; then
  kate create atespace "${SUBSTRATE_ATESPACE}"
fi
# `get access-policy` exits 0 and says so when there is none.
policy=$(kate get access-policy -a "${SUBSTRATE_ATESPACE}" -o yaml)
if grep -q '^bindings:' <<< "${policy}"; then
  grep -q "user:${SUBSTRATE_PRINCIPAL}\$" <<< "${policy}" ||
    fail "atespace ${SUBSTRATE_ATESPACE} has an access policy without ${SUBSTRATE_PRINCIPAL}; fix it with 'kubectl ate update access-policy' or run 'make substrate-down'"
else
  kate create access-policy -a "${SUBSTRATE_ATESPACE}" -f - <<EOF
metadata:
  name: default
bindings:
- role: editor
  members:
  - user:${SUBSTRATE_PRINCIPAL}
EOF
fi

# The credential provider resolves an egress rule's Secret only for the
# namespaces its policy lets the atespace read.
log "letting atespace ${SUBSTRATE_ATESPACE} read Secrets in namespace ${SUBSTRATE_E2E_NAMESPACE}"
ns_policy=$(kubectl -n ate-system get configmap k8s-credential-provider-namespace-policy -o jsonpath='{.data.namespace-policy\.yaml}')
if ! grep -q "atespace: ${SUBSTRATE_ATESPACE}\$" <<< "${ns_policy}"; then
  grep -q '^policies: \[\]$' <<< "${ns_policy}" ||
    fail "the credential provider's namespace policy has other atespaces; add ${SUBSTRATE_ATESPACE} to ate-system/k8s-credential-provider-namespace-policy by hand"
  kubectl -n ate-system create configmap k8s-credential-provider-namespace-policy --dry-run=client -o yaml \
    --from-literal=namespace-policy.yaml="policies:
- atespace: ${SUBSTRATE_ATESPACE}
  allowedNamespaces:
  - ${SUBSTRATE_E2E_NAMESPACE}
" | kubectl apply -f -
  kubectl -n ate-system rollout restart deployment k8s-credential-provider
  kubectl -n ate-system rollout status deployment k8s-credential-provider --timeout=120s
fi

# 5. The controller config. Keys follow design §13 and config/actors.go; the
# paths are where the controller Deployment must project the token and trust
# bundle (see the comment block). The issuer is the one Substrate installed.
issuer=$(kubectl -n ate-system get deployment ate-idp-server \
  -o jsonpath='{.spec.template.spec.containers[0].args}' | grep -o '"--issuer=[^"]*"' | sed 's/"--issuer=\(.*\)"/\1/')
[ -n "${issuer}" ] || fail "could not read --issuer from deployment ate-system/ate-idp-server"

cat > "${SUBSTRATE_CONFIG}" <<EOF
# Generated by hack/substrate/up.sh for Substrate ${SUBSTRATE_VERSION} on k3d cluster
# ${SUBSTRATE_CLUSTER}. Merge under data.config of workflow-controller-configmap.
#
# The controller Deployment needs, in namespace ${SUBSTRATE_E2E_NAMESPACE} (labelled ate.dev/api-access=true):
#   - a projected ServiceAccount token, audience api.ate-system.svc, at tokenFile;
#   - the ClusterTrustBundle of signer servicedns.podcert.ate.dev/identity
#     (labelSelector podcert.ate.dev/canarying=live) at caFile.
actors:
  substrate:
    address: api.ate-system.svc:443
    caFile: /var/run/ate/trust-bundle.pem
    tokenFile: /var/run/secrets/ate/token
    issuer:
      url: ${issuer}
      trustBundle:
        signerName: servicedns.podcert.ate.dev/identity
    # executorImage is left out: it defaults to the controller's executor
    # image, which must be pinned by digest. The e2e suite sets it to
    # E2E_ACTOR_EXECUTOR_IMAGE, the argoexec image under test.
    atespaces:
      ${SUBSTRATE_E2E_NAMESPACE}: ${SUBSTRATE_ATESPACE}
EOF

log "Substrate ${SUBSTRATE_VERSION} is up on ${SUBSTRATE_CONTEXT} in $(( $(date +%s) - started ))s"
log "controller config written to ${SUBSTRATE_CONFIG}:"
cat "${SUBSTRATE_CONFIG}"
