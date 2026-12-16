# Try Actor Templates Locally

> v4.2 and after

This page sets up a local cluster with [Agent Substrate](https://github.com/agent-substrate/substrate) and Argo Workflows, and runs two [actor template](actor-template.md) examples on it.
It is for trying the feature, not for production: see [Configuring Agent Substrate](actor-template.md#configuring-agent-substrate) for a real installation.

## Prerequisites

* Linux, or Docker Desktop, with at least 8 GiB of memory and 15 GB of free disk for Docker.
* [Go](https://go.dev/doc/install), with its `bin` directory (`$(go env GOPATH)/bin`) in your `PATH`.
* [`kubectl`](https://kubernetes.io/docs/tasks/tools/) v1.31 or later, `git` and [`jq`](https://jqlang.org/).
* The [Argo CLI](walk-through/argo-cli.md) v4.2 or later.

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
A worker keeps 64Mi of its memory for itself, so these have room for one actor of 2Gi, the largest in the examples below:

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
        memory: 2560Mi
      limits:
        cpu: "2"
        memory: 2560Mi
EOF
kubectl -n ate-workers wait --for=create deployment/try-argo --timeout=60s
kubectl -n ate-workers rollout status deployment/try-argo --timeout=5m
```

## 2. Install Argo Workflows

Install the [quick start](quick-start.md) manifests, which include MinIO for artifacts:

```bash
ARGO_WORKFLOWS_VERSION="v4.2.0"
kubectl create namespace argo
kubectl apply --server-side -n argo -f "https://github.com/argoproj/argo-workflows/releases/download/${ARGO_WORKFLOWS_VERSION}/quick-start-minimal.yaml"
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

Give the workflow controller a token for Agent Substrate and the trust bundle of its control API:

```bash
kubectl -n argo patch deployment workflow-controller -p '
spec:
  template:
    spec:
      containers:
      - name: workflow-controller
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
```

Turn actor templates on, with the executor image pinned by digest, and the hosts the first example downloads from:

```bash
executor=quay.io/argoproj/argoexec:${ARGO_WORKFLOWS_VERSION}
executor_digest=$(docker buildx imagetools inspect "$executor" --format '{{.Manifest.Digest}}')
cat > actors-patch.yaml <<EOF
data:
  actors: |
    substrate:
      address: api.ate-system.svc:443
      caFile: /var/run/ate/trust-bundle.pem
      tokenFile: /var/run/secrets/ate/token
      issuer:
        url: https://idp.ate-system.svc
        trustBundle:
          signerName: servicedns.podcert.ate.dev/identity
      executorImage: ${executor}@${executor_digest}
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
kubectl -n argo rollout status deployment/workflow-controller --timeout=5m
kubectl -n argo rollout status deployment/minio --timeout=5m
```

## 4. Run an actor step

[`actor-warm-ci.yaml`](https://github.com/argoproj/argo-workflows/blob/main/examples/actor-warm-ci.yaml) builds a Go module once in an actor, then tests two of its packages at the same time, each in a fork of that actor:

```bash
argo submit -n argo --watch \
  "https://raw.githubusercontent.com/argoproj/argo-workflows/${ARGO_WORKFLOWS_VERSION}/examples/actor-warm-ci.yaml"
```

The `warm` step clones the repository, downloads its modules and compiles it.
Each `test` step starts from a copy of that actor, with the source, the module cache and the build cache already in place, so it only runs the tests.
The workflow takes about a minute once the images are pulled.
While it runs, `kubectl ate get actors -a argo` shows the actors in Agent Substrate, and `argo get -n argo @latest` lists them in the workflow.
Every actor is deleted when the workflow completes.

## 5. Run an agent

[`actor-agent.yaml`](https://github.com/argoproj/argo-workflows/blob/main/examples/actor-agent.yaml) asks a model for a draft, waits for your feedback, then asks the model to revise, in one actor that keeps the conversation.
The answers come from a model, so they differ from run to run.
You need an API key and the name of a model for an OpenAI-compatible chat completions endpoint, for example:

| Provider | URL |
|---|---|
| OpenRouter | `https://openrouter.ai/api/v1/chat/completions` |
| Google Gemini | `https://generativelanguage.googleapis.com/v1beta/openai/chat/completions` |
| Groq | `https://api.groq.com/openai/v1/chat/completions` |
| OpenAI | `https://api.openai.com/v1/chat/completions` |
| Anthropic | `https://api.anthropic.com/v1/chat/completions` |
| Mistral | `https://api.mistral.ai/v1/chat/completions` |

The provider's account may need credit: without it, OpenRouter answers `402` for paid models, and its free ones, whose names end in `:free`, can be rate limited (`429`).

The key never enters the actor: Agent Substrate's egress gateway puts it in the request on its way out.
Save the key in a Secret.
This command waits for you to paste the key and press Enter, and does not show it:

```bash
read -rs API_KEY && printf %s "$API_KEY" | kubectl -n argo create secret generic inference-api-key --from-file=token=/dev/stdin; unset API_KEY
```

Let Agent Substrate's credential provider read Secrets in the `argo` namespace for actors in the `argo` atespace.
This replaces the provider's policy, which is empty after step 1, and takes up to about a minute to apply:

```bash
kubectl -n ate-system patch configmap k8s-credential-provider-namespace-policy --type merge -p '
data:
  namespace-policy.yaml: |
    policies:
    - atespace: argo
      allowedNamespaces: [argo]
'
```

Let actors reach your provider's host, with the key in their requests' `Authorization` header:

```bash
INFERENCE_HOST=openrouter.ai    # the host in your provider's URL
cat >> actors-patch.yaml <<EOF
      - host: ${INFERENCE_HOST}
        credential:
          prefix: "Bearer "
          secretKeyRef:
            name: inference-api-key
            key: token
EOF
kubectl -n argo patch configmap workflow-controller-configmap --patch-file actors-patch.yaml
```

Submit the workflow with your provider's URL and a model it serves:

```bash
INFERENCE_URL=https://openrouter.ai/api/v1/chat/completions    # your provider's URL
INFERENCE_MODEL=your-model                                     # a model your provider serves
argo submit -n argo \
  "https://raw.githubusercontent.com/argoproj/argo-workflows/${ARGO_WORKFLOWS_VERSION}/examples/actor-agent.yaml" \
  -p url="$INFERENCE_URL" -p model="$INFERENCE_MODEL"
```

When `argo get -n argo @latest` shows the workflow waiting at `review`, read the draft:

```bash
argo get -n argo @latest -o json \
  | jq -r '.status.nodes[] | select(.displayName == "draft").outputs.parameters[0].value'
```

Then give your feedback and resume the workflow:

```bash
argo node set -n argo @latest --node-field-selector displayName=review -p feedback="Shorter, and in plain words."
argo resume -n argo @latest
argo watch -n argo @latest
```

The actor is suspended while the workflow waits, and resumes with the conversation in place.
Read the revised answer as you read the draft, with `revise` instead of `draft`.

## 6. Clean up

Delete the cluster and its registry, from the Agent Substrate checkout:

```bash
hack/delete-kind-cluster.sh
```
