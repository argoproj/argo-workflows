## What's New?

The [changelog](https://github.com/argoproj/argo-workflows/blob/main/CHANGELOG.md) lists the changes in this release. For the features of this minor version, read [new features](https://argo-workflows.readthedocs.io/en/$docs_version/new-features/) and the announcement on [our blog](https://blog.argoproj.io).

## Breaking Changes and Known Issues

Check the [upgrading guide](https://argo-workflows.readthedocs.io/en/$docs_version/upgrading/) and search for [existing issues on GitHub](https://github.com/argoproj/argo-workflows/issues).

## Signatures

Argo Workflows signs the images and the CLI checksums with [cosign](https://docs.sigstore.dev/cosign/) in two formats: the Sigstore bundle format, and an older format that is deprecated. If you verify signatures, including with an admission controller, use the Sigstore bundle format. See [verify the signatures](https://argo-workflows.readthedocs.io/en/$docs_version/installation/#verify-the-signatures).

## Installation

These commands install the CLI and the production manifest. To try Argo Workflows on a local cluster, follow the [quick start](https://argo-workflows.readthedocs.io/en/latest/quick-start/) instead.

### CLI

#### Mac / Linux

Available via `curl`. The block detects your OS and architecture, downloads the binary and the checksums, verifies the download, unzips it, installs it into your path and removes the downloaded files, then prints the installed version. Each step from the first download on runs only if the one before it succeeds. If you are root, leave out `sudo`.

```bash
ARGO_OS="darwin"
if [[ "$(uname -s)" != "Darwin" ]]; then
  ARGO_OS="linux"
fi

ARGO_ARCH="$(uname -m)"
case "$ARGO_ARCH" in
  x86_64) ARGO_ARCH="amd64" ;;
  aarch64) ARGO_ARCH="arm64" ;;
esac

curl -fsSLO "https://github.com/argoproj/argo-workflows/releases/download/$version/argo-$ARGO_OS-$ARGO_ARCH.gz" &&
  curl -fsSLO "https://github.com/argoproj/argo-workflows/releases/download/$version/argo-workflows-cli-checksums.txt" &&
  if command -v shasum >/dev/null; then
    grep "argo-$ARGO_OS-$ARGO_ARCH.gz" argo-workflows-cli-checksums.txt | shasum -a 256 -c -
  else
    grep "argo-$ARGO_OS-$ARGO_ARCH.gz" argo-workflows-cli-checksums.txt | sha256sum -c -
  fi &&
  gunzip -f "argo-$ARGO_OS-$ARGO_ARCH.gz" &&
  sudo install -m 0755 "argo-$ARGO_OS-$ARGO_ARCH" /usr/local/bin/argo &&
  rm "argo-$ARGO_OS-$ARGO_ARCH" argo-workflows-cli-checksums.txt &&
  argo version
```

### Controller and Server

```bash
kubectl create namespace argo
kubectl apply --server-side -n argo -f https://github.com/argoproj/argo-workflows/releases/download/$version/install.yaml
```

`--server-side` is required. Without it, `kubectl apply` rejects the largest CRDs with `metadata.annotations: Too long` and the Workflow Controller fails to start.

`install.yaml` gives workflow pods no permissions, so a workflow you submit now ends in `Error` with `workflowtaskresults.argoproj.io is forbidden`. First create the Role on the [workflow RBAC](https://argo-workflows.readthedocs.io/en/latest/workflow-rbac/) page and bind it to the service account your workflows run as. The Argo Server asks for a login token: create an [access token](https://argo-workflows.readthedocs.io/en/latest/access-token/) to use the UI or the API, and give its Role the permissions you need, such as `create` on `workflows` to submit Workflows from the UI.
