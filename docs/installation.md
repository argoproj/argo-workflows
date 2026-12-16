# Installation

## Non-production installation

If you just want to try out Argo Workflows in a non-production environment (including on desktop via minikube/kind/k3d etc) follow the [quick-start guide](quick-start.md).

## Production installation

### Installation Methods

#### Official release manifests

Choose a release on the [releases page](https://github.com/argoproj/argo-workflows/releases).
Prefer the newest full release: the highest version number that is not a pre-release.

Set the release in an environment variable, replacing `v4.1.7` with the release you chose:

```bash
ARGO_WORKFLOWS_VERSION="v4.1.7"
```

Install the Workflow Controller and Argo Server:

```bash
kubectl create namespace argo
kubectl apply --server-side -n argo -f "https://github.com/argoproj/argo-workflows/releases/download/${ARGO_WORKFLOWS_VERSION}/install.yaml"
```

`--server-side` is required for the [full CRDs](#full-crds).

`install.yaml` gives workflow pods no permissions, so a Workflow you submit now ends in `Error` with `workflowtaskresults.argoproj.io is forbidden`.
First create the Role on the [workflow RBAC](workflow-rbac.md) page and bind it to the ServiceAccount your Workflows run as.
The Argo Server asks for a login token: create an [access token](access-token.md) to use the UI or the API, and give its Role the permissions you need, such as `create` on `workflows` to submit Workflows from the UI.

You can use Kustomize to patch your preferred [configurations](managed-namespace.md) on top of the base manifest.

!!! Note "Use a full hash"
    If you are using a [remote base](https://github.com/kubernetes-sigs/kustomize/blob/ab519fdc13ded9875e42d70ac8a5b1b9023a2dbb/examples/remoteBuild.md) with Kustomize, you should specify the full commit hash of the release, not a tag or a branch name.

This command prints the commit hash of the release:

```bash
git ls-remote https://github.com/argoproj/argo-workflows "refs/tags/${ARGO_WORKFLOWS_VERSION}"
```

For `v4.1.7`, the hash is `21748f1a8b8df09c8f8b1d8d3c8d701d93991f29`.
The manifests in the repository use the `latest` image tag, even at a release commit, so also set the image tags to the release.
This `kustomization.yaml` is a cluster install of `v4.1.7`:

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - https://github.com/argoproj/argo-workflows/manifests/cluster-install?ref=21748f1a8b8df09c8f8b1d8d3c8d701d93991f29
images:
  - name: quay.io/argoproj/argocli
    newTag: v4.1.7
  - name: quay.io/argoproj/workflow-controller
    newTag: v4.1.7
```

Apply it, instead of `install.yaml`, from the directory that contains the file:

```bash
kubectl create namespace argo
kubectl apply --server-side -k .
```

!!! Warning "The `latest` image tag"
    The `latest` image tag is built from the tip of the `main` branch and may not be stable.
    In production, you should use a specific release version.

#### Full CRDs

As of version 4.0, the official release manifests use CRDs with full validation information.
They must be applied using [server-side apply](https://kubernetes.io/docs/reference/using-api/server-side-apply/) to workaround [Kubernetes size limits](https://github.com/kubernetes/kubernetes/issues/82292).

If your installation tooling cannot perform server-side apply, you can install the full CRDs with the [CRD installer image](crd-installer.md).

#### Argo Workflows Helm Chart

You can install Argo Workflows using the community maintained [Helm charts](https://github.com/argoproj/argo-helm).

### Verify the signatures

Release images and the CLI checksums are signed with [cosign](https://docs.sigstore.dev/cosign/).
The public key is the `argo-workflows-cosign.pub` asset of each release.

v4.2 and later are signed in two formats: the Sigstore bundle format, and an older format that is deprecated.
Earlier releases have only the older format.

These commands need cosign v3 or later, and verify the Sigstore bundle format.
Replace `v4.2.0` with the release you chose, which must be v4.2.0 or later:

```bash
ARGO_WORKFLOWS_VERSION="v4.2.0"
RELEASE_URL="https://github.com/argoproj/argo-workflows/releases/download/${ARGO_WORKFLOWS_VERSION}"

curl -fsSLO "${RELEASE_URL}/argo-workflows-cosign.pub"
curl -fsSLO "${RELEASE_URL}/argo-workflows-cli-checksums.txt"
curl -fsSLO "${RELEASE_URL}/argo-workflows-cli-checksums.txt.sigstore.json"

# the CLI checksums
cosign verify-blob --key argo-workflows-cosign.pub \
  --bundle argo-workflows-cli-checksums.txt.sigstore.json \
  argo-workflows-cli-checksums.txt

# an image
cosign verify --key argo-workflows-cosign.pub "quay.io/argoproj/workflow-controller:${ARGO_WORKFLOWS_VERSION}"
```

To verify a release before v4.2.0, or the older format of a later release, use these commands.
Replace `v4.1.7` with the release you chose.
With cosign v2, leave out `--new-bundle-format=false`:

```bash
ARGO_WORKFLOWS_VERSION="v4.1.7"
RELEASE_URL="https://github.com/argoproj/argo-workflows/releases/download/${ARGO_WORKFLOWS_VERSION}"

curl -fsSLO "${RELEASE_URL}/argo-workflows-cosign.pub"
curl -fsSLO "${RELEASE_URL}/argo-workflows-cli-checksums.txt"
curl -fsSLO "${RELEASE_URL}/argo-workflows-cli-checksums.sig"

# the CLI checksums
cosign verify-blob --key argo-workflows-cosign.pub \
  --signature argo-workflows-cli-checksums.sig \
  argo-workflows-cli-checksums.txt

# an image
cosign verify --new-bundle-format=false --key argo-workflows-cosign.pub "quay.io/argoproj/workflow-controller:${ARGO_WORKFLOWS_VERSION}"
```

## Installation options

Determine your base installation option.

* A **cluster install** will watch and execute workflows in all namespaces. This is the default installation option when installing using the official release manifests.
* A **namespace install** only executes workflows in the namespace it is installed in (typically `argo`). Look for `namespace-install.yaml` in the [release assets](https://github.com/argoproj/argo-workflows/releases/latest).
* A **managed namespace install**: only executes workflows in a separate namespace from the one it is installed in. See [Managed Namespace](managed-namespace.md) for more details.

## Additional installation considerations

Review the following:

* [Workflow RBAC](workflow-rbac.md)
* [Security](security.md).
* [Scaling](scaling.md) and [running at massive scale](running-at-massive-scale.md).
* [High-availability](high-availability.md)
* [Disaster recovery](disaster-recovery.md)
