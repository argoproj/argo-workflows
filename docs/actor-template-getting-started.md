# Try Actor Templates Locally

> v4.2 and after

This page sets up a local cluster with [Agent Substrate](https://github.com/agent-substrate/substrate) and Argo Workflows, and runs an [actor template](actor-template.md) example on it.
It is for trying the feature, not for production: see [Configuring Actor Templates](configure-actor-templates.md) for a real installation.

## Prerequisites

* Docker, with at least 8 GiB of memory and 15 GB of free disk: on Linux, or with Docker Desktop on a Mac.
* [Go](https://go.dev/doc/install), with its `bin` directory (`$(go env GOPATH)/bin`) in your `PATH`.
* [`kubectl`](https://kubernetes.io/docs/tasks/tools/) v1.31 or later, `git` and [`jq`](https://jqlang.org/).
* The [Argo CLI](walk-through/argo-cli.md) v4.2 or later, unless you build Argo Workflows from source, which builds the CLI too.
* To build from source, also `make` and a checkout of Argo Workflows.

The Argo Workflows [dev container](running-locally.md#development-container) has everything you need to build from source, so you can run the whole guide in it, on Linux or on a Mac with Docker Desktop.
There, start in a directory outside your checkout, such as `~`, because step 1 clones Agent Substrate into the current directory.

Run all the commands in one shell, since later ones use variables that earlier ones set.

## 1. Install Agent Substrate

These commands follow Agent Substrate's [quickstart](https://github.com/agent-substrate/substrate/blob/v1.1.0/docs/get-started/quickstart.md), but install its release images instead of building them, and gVisor sandboxes only.
`create-kind-cluster.sh` deletes an existing kind cluster named `kind`.

```bash
git clone --branch v1.1.0 https://github.com/agent-substrate/substrate.git
cd substrate
hack/create-kind-cluster.sh
export ATE_INSTALL_KIND=true
go run ./cmd/ate-setup deploy ate-system \
  --image-repo ghcr.io/agent-substrate/substrate --image-tag v1.1.0 \
  --sandbox-classes=gvisor --rollout-timeout=5m \
  --credential-provider='{"name":"k8s.io"}' \
  --ingress-allowed-spiffe-ids=spiffe://cluster.local/ns/ate-system/sa/atenet-client
go install ./cmd/kubectl-ate
```

Wait for the bucket that Agent Substrate stores snapshots in, which the installer does not wait for; until it exists, an actor's first snapshot fails:

```bash
kubectl -n ate-system wait --for=condition=complete job/rustfs-bucket-init --timeout=5m
```

Create a pool of two workers for the actors to run on.
A worker keeps 64Mi of its memory for itself, so these have room for one actor of 1Gi, the size of the actors in the example below:

```bash
worker_image=ghcr.io/agent-substrate/substrate/ateworker-gvisor
worker_digest=$(docker buildx imagetools inspect "${worker_image}:v1.1.0" --format '{{.Manifest.Digest}}')
kubectl create namespace ate-workers
kubectl apply -f - <<EOF
apiVersion: ate.dev/v1
kind: WorkerPool
metadata:
  name: try-argo
  namespace: ate-workers
spec:
  replicas: 2
  workerImage: ${worker_image}@${worker_digest}
  sandboxClasses:
  - name: gvisor
  template:
    resources:
      requests:
        cpu: 250m
        memory: 1536Mi
      limits:
        cpu: "1"
        memory: 1536Mi
EOF
kubectl -n ate-workers wait --for=create deployment/try-argo --timeout=60s
kubectl -n ate-workers rollout status deployment/try-argo --timeout=5m
```

## 2. Install Argo Workflows

Install the [quick start](quick-start.md) manifests, which include MinIO for artifacts, either from a release or from source.
Both ways set `argo_files`, where later steps find the manifests and examples, and `executor`, the executor image.

### From a release

```bash
ARGO_WORKFLOWS_VERSION="v4.2.0"
argo_files="https://raw.githubusercontent.com/argoproj/argo-workflows/${ARGO_WORKFLOWS_VERSION}"
executor="quay.io/argoproj/argoexec:${ARGO_WORKFLOWS_VERSION}"
kubectl create namespace argo
kubectl apply --server-side -n argo -f "https://github.com/argoproj/argo-workflows/releases/download/${ARGO_WORKFLOWS_VERSION}/quick-start-minimal.yaml"
```

### From source

Use this to try a version that is not released yet, such as a branch.
Change to the root of your Argo Workflows checkout, in the same shell, then build its images, push them to the registry that `create-kind-cluster.sh` started, and build the CLI:

```bash
argo_files="$PWD"
executor=localhost:5001/argoexec:latest
for image in workflow-controller argoexec argocli; do
  make "${image}-image" VERSION=latest IMAGE_NAMESPACE=localhost:5001 DOCKER_PUSH=true K3D=false
done
make cli
export PATH="$PWD/dist:$PATH"
```

Install the checkout's manifests with those images:

```bash
kubectl create namespace argo
sed 's|image: quay.io/argoproj/|image: localhost:5001/|' manifests/quick-start-minimal.yaml \
  | kubectl apply --server-side -n argo -f -
```

## 3. Connect Argo Workflows to Agent Substrate

Let the workflow controller call Agent Substrate, and give the `argo` namespace an atespace of the same name:

```bash
kubectl label namespace argo ate.dev/api-access=true
kubectl ate create atespace argo
kubectl ate create access-policy -a argo -f - <<EOF
metadata:
  name: default
bindings:
- role: editor
  members:
  - user:system:serviceaccount:argo:argo
EOF
```

Prepare the `argo` namespace for actor steps, with the manifest from [Preparing a namespace](configure-actor-templates.md#preparing-a-namespace): the Service through which actors reach the workflow's argo-agent, and the workflow controller's permission to read it:

```bash
kubectl apply -n argo -f "${argo_files}/manifests/components/actors/argo-agents.yaml"
```

Give the workflow controller a token for Agent Substrate and the trust bundle of its control API, as in [The workflow controller's credentials](configure-actor-templates.md#the-workflow-controllers-credentials):

```bash
kubectl -n argo patch deployment workflow-controller -p '
spec:
  template:
    spec:
      containers:
      - name: workflow-controller
        env:
        - {name: COMPLETED_REQUEUE_TIME_MS, value: "1000"}
        volumeMounts:
        - {name: ate-trust-bundle, mountPath: /var/run/ate, readOnly: true}
        - {name: ate-token, mountPath: /var/run/secrets/ate, readOnly: true}
      volumes:
      - name: ate-trust-bundle
        projected:
          sources:
          - clusterTrustBundle:
              signerName: servicedns.podcert.ate.dev/identity
              labelSelector: {matchLabels: {podcert.ate.dev/canarying: live}}
              path: trust-bundle.pem
      - name: ate-token
        projected:
          sources:
          - serviceAccountToken: {audience: api.ate-system.svc, path: token}
'
kubectl -n argo rollout status deployment/workflow-controller --timeout=5m
```

`COMPLETED_REQUEUE_TIME_MS`, an opt-in prototype, makes the workflow move on sooner after each step ends, instead of up to `DEFAULT_REQUEUE_TIME` later: see [How the workflow controller calls Agent Substrate](configure-actor-templates.md#how-the-workflow-controller-calls-agent-substrate).
Wait for the rollout before the next step: the workflow controller reads `caFile` when it applies the `actors` configuration, and stops if the file is not mounted yet.

Turn actor templates on, with the hosts the example downloads from.
The executor image, which argo-agent and the actors both use, must be pinned by digest:

```bash
executor_digest=$(docker buildx imagetools inspect "$executor" --format '{{.Manifest.Digest}}')
cat > actors-patch.yaml <<EOF
data:
  executor: |
    image: ${executor}@${executor_digest}
  actors: |
    substrate:
      address: api.ate-system.svc:443
      caFile: /var/run/ate/trust-bundle.pem
      tokenFile: /var/run/secrets/ate/token
      issuer:
        url: https://idp.ate-system.svc
        trustBundle:
          signerName: servicedns.podcert.ate.dev/identity
      egress:
      - host: github.com
      - host: proxy.golang.org
      - host: sum.golang.org
EOF
kubectl -n argo patch configmap workflow-controller-configmap --patch-file actors-patch.yaml
```

Actors reach MinIO through Agent Substrate's egress gateway, which needs MinIO's full service name:

```bash
kubectl -n argo get configmap artifact-repositories -o yaml \
  | sed 's/minio:9000/minio.argo.svc.cluster.local:9000/' \
  | kubectl replace -f -
kubectl -n argo rollout status deployment/minio --timeout=5m
```

## 4. Run actor steps

[`actor-warm-ci.yaml`](https://github.com/argoproj/argo-workflows/blob/main/examples/actor-warm-ci.yaml) builds a Go module once in an actor, then tests two of its packages at the same time, each in a fork of that actor:

```bash
argo submit -n argo --watch \
  "${argo_files}/examples/actor-warm-ci.yaml"
```

The `warm` task clones the repository, downloads its modules and compiles it.
Each `test` task starts from a copy of that actor, with the source, the module cache and the build cache already in place, so it only runs the tests.
The first run takes longer than later ones, while Agent Substrate takes the image's first snapshot.
While it runs, `kubectl ate get actors -a argo` shows the actors in Agent Substrate, and `argo get -n argo @latest -o json | jq .status.actors` shows the workflow's records of them.
Every actor is deleted when the workflow completes.

## 5. Clean up

Delete the cluster and its registry, from the Agent Substrate checkout:

```bash
hack/delete-kind-cluster.sh
```
