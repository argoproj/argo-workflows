# Configuring Actor Templates

> v4.2 and after

!!! note "Beta"
    Actor templates are a beta feature.
    They are off by default, and their fields, configuration and behavior may change in incompatible ways in future minor releases.

This page is for the cluster administrator who connects the workflow controller to [Agent Substrate](https://github.com/agent-substrate/substrate), so that workflows can run [actor templates](actor-template.md).
To try actor templates on a local cluster first, see [Try Actor Templates Locally](actor-template-getting-started.md).

## Requirements

* Agent Substrate v1.1.0 or later, with its egress gateway and its identity provider.
* A Kubernetes version that Agent Substrate v1.1.0 supports, and that serves the ClusterTrustBundle and PodCertificateRequest APIs.
  Kubernetes 1.37 and later serve both at `certificates.k8s.io/v1`.
  Kubernetes 1.35 and 1.36 serve them only at `certificates.k8s.io/v1beta1`, which you must turn on: enable the `ClusterTrustBundle`, `ClusterTrustBundleProjection` and `PodCertificateRequest` feature gates on the API server, the controller manager and the kubelets, and start the API server with `--runtime-config=certificates.k8s.io/v1beta1=true`.
* An S3 artifact repository, for actor steps with artifacts or archived logs.

### What the ClusterTrustBundle requirement means

The workflow controller and every argo-agent pod that serves actors get a certificate authority of Agent Substrate as a projected ClusterTrustBundle volume.
The workflow controller uses it to verify Agent Substrate's control API, and argo-agent uses it to verify the issuer of the tokens that actors present.
On a cluster that does not serve the ClusterTrustBundle API, or whose kubelets don't project it, the kubelet can't mount the volume, so these pods never start.
The workflow controller's pod then stays in `ContainerCreating`, and with it every workflow, not only those with actor steps.
If only argo-agent's pod can't start, the workflow's actor steps stay `Pending`, and so do its HTTP and plugin steps, which argo-agent runs too, until their `pendingTimeout` or `timeout`, or the workflow's `activeDeadlineSeconds`, fails them.
Check that your cluster serves the API before you change the workflow controller's Deployment:

```bash
kubectl api-resources --api-group=certificates.k8s.io | grep -i clustertrustbundles
```

## Setting up

1. Install Agent Substrate v1.1.0 or later.
2. [Prepare each namespace](#preparing-a-namespace) whose workflows run actor steps.
3. Label the workflow controller's namespace `ate.dev/api-access=true`, so that Agent Substrate admits the workflow controller to its control API.
4. [Give the workflow controller its credentials](#the-workflow-controllers-credentials).
5. Push the `argoexec` image to a registry that Agent Substrate can pull from, and pin it by digest in `actors.substrate.executorImage`.
6. [Set `actors` in the `workflow-controller-configmap`](#the-actors-configuration).

### Preparing a namespace

The actors of a namespace live in the Agent Substrate atespace of the same name.
For each namespace whose workflows run actor steps:

1. Create the atespace of the same name, and make the workflow controller's ServiceAccount an `editor` of it in the atespace's access policy, for example with `kubectl ate create atespace team-a` and `kubectl ate create access-policy`.
2. Apply the manifest [`manifests/components/actors/argo-agents.yaml`](https://github.com/argoproj/argo-workflows/blob/main/manifests/components/actors/argo-agents.yaml), from the same version as your install, to the namespace. The install manifests do not include it:

    ```bash
    kubectl apply -n team-a -f https://raw.githubusercontent.com/argoproj/argo-workflows/v4.2.0/manifests/components/actors/argo-agents.yaml
    ```

    It holds a headless Service `argo-agents`, and a Role and RoleBinding `argo-agents`.
    The same manifest is a Kustomize component, `manifests/components/actors`, which you can add to a namespace's kustomization instead.
    Replace `team-a` with the namespace and `v4.2.0` with your version.
    If the workflow controller's ServiceAccount is not `argo` in the namespace `argo`, change the RoleBinding's subject.
    Actors reach the workflow's argo-agent through the headless Service `argo-agents`, and the Role lets the workflow controller check that the Service exists.
    If the Service is missing, or the workflow controller can't read it, actor steps error at once, ending in the `Error` phase, and say which.
3. Give the workflows' ServiceAccounts the [RBAC that argo-agent needs](#rbac).

Agent Substrate does not isolate the actors of one atespace from each other, so don't share an atespace with another user of the same Agent Substrate.
kagent, for example, also names its atespaces after namespaces.
Agent Substrate does not let you reuse the name of a deleted atespace, so a namespace that you delete and create again can't run actor steps.

### The workflow controller's credentials

Give the workflow controller's Deployment a projected ServiceAccount token with audience `api.ate-system.svc`, and the certificate authority of Agent Substrate's control API, as a projected ClusterTrustBundle of signer `servicedns.podcert.ate.dev/identity` with the label `podcert.ate.dev/canarying: live`:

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

The workflow controller gives each argo-agent pod that serves actors the issuer's certificate authority the same way, from `actors.substrate.issuer.trustBundle.signerName`.

## The `actors` configuration

Actor templates are available while `actors.substrate` is set in the `workflow-controller-configmap`:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: workflow-controller-configmap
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
      executorImage: quay.io/argoproj/argoexec:v4.2.0@sha256:<digest>
```

Replace `<digest>` with the digest of the image you pushed.

| Key | Required | Meaning |
|---|---|---|
| `substrate.address` | Yes | Agent Substrate's control API, as `host:port`. |
| `substrate.caFile` | Yes | The PEM file of the certificate authorities of the control API's TLS certificate. The workflow controller reads it when it applies the configuration only: see [Rotating the certificate authority](#rotating-the-certificate-authority). |
| `substrate.tokenFile` | Yes | The projected ServiceAccount token the workflow controller presents to the control API. The workflow controller reads a rotated token. |
| `substrate.issuer.url` | Yes | The `https` URL of the issuer of the tokens that actors present to argo-agent. |
| `substrate.issuer.trustBundle.signerName` | Yes | The signer of the ClusterTrustBundle that holds the issuer's certificate authority. |
| `substrate.executorImage` | See [The executor image](#the-executor-image) | The `argoexec` image that runs in every actor, pinned by digest. |
| `substrate.clusterDomain` | No | The cluster's DNS domain. Default `cluster.local`. |
| `substrate.workerSelector` | No | The labels of the Agent Substrate worker pools that every actor runs on, at most 10. Default: any worker pool. |
| `substrate.egress` | No | Hosts that every actor may reach. See [Egress](#egress). |
| `limits.max.cpu`, `limits.max.memory` | No | The largest size an actor template may ask for. Default: no limit. See [Actor size](#actor-size). |
| `signedURLLifetimeSeconds` | No | The longest an actor step's pre-signed S3 URLs stay valid, from 60 to 604800 (7 days). Default 21600 (6 hours). |

The [`workflow-controller-configmap` reference](workflow-controller-configmap.md) describes each key.

The workflow controller applies a changed `actors` key without a restart.
An `actors` key that does not parse, or a setting that is missing or not valid, for example an `executorImage` without a digest, stops the workflow controller, at start-up and on a change, and it logs the reason.
So does a `caFile` that the workflow controller can't read, as it reads the file when it applies the configuration: mount the file before you set `actors`.

`templateDefaults.actor` in the `workflowDefaults` of the `workflow-controller-configmap` is ignored: the workflow controller drops it when it reads the configuration, logs an error and records a Warning event `InvalidWorkflowDefaults` on the `workflow-controller-configmap`.
`templateDefaults.actor` in a namespace's [workflow defaults](default-workflow-specs.md) ConfigMap is ignored too, without an event.
Set actor fields on each template.

### Rotating the certificate authority

The workflow controller reads `caFile` only when it applies the `actors` configuration, not when the file changes.
After Agent Substrate's certificate authority rotates, restart the workflow controller, or change the `actors` key, so that it reads the new file.

### The executor image

The actors run the steps with `argoexec`, mounted from `actors.substrate.executorImage`.
Agent Substrate requires it pinned by digest, because a change of image invalidates the snapshots.
The image is used as you give it: the workflow controller does not resolve a tag to a digest.
Without `executorImage`, actors use the workflow controller's executor image: `--executor-image`, else `executor.image` in the `workflow-controller-configmap`, else `quay.io/argoproj/argoexec:<version>`.
That last one is not pinned by digest, so set one of the others, or `executorImage`.

### Actor size

An actor's size is reserved whole on its Agent Substrate worker while it runs, unlike a pod's requests and limits, and a suspended actor holds none.
Agent Substrate does not overcommit its workers, so the sizes of the running actors bound how many fit on a worker.
An actor whose template sets no size gets 1 CPU and 1Gi of memory, so `limits.max` must allow at least that.
The workflow controller refuses a template that asks for more than `limits.max` when the workflow starts, and checks each actor step again when it runs, against the `limits.max` in force then.
An actor larger than every worker that `workerSelector` picks errors its step at once, which ends in the `Error` phase.
An actor that fits a worker, but finds none with room, waits in `Pending` until one has room.

### Egress

Besides argo-agent and the S3 endpoint of the workflow's artifact repository, an actor reaches only the hosts in `actors.substrate.egress`, each over HTTPS on port 443:

```yaml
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
      executorImage: quay.io/argoproj/argoexec:v4.2.0@sha256:<digest>
      egress:
      - host: github.com
      - host: pypi.org
```

List each host once, as a lowercase DNS name, and none under `svc.<clusterDomain>`: the workflow controller adds the rule through which actors reach argo-agent.
An actor step's artifacts may be in an S3 store other than the artifact repository's only if its host is in `egress`.

The egress gateway intercepts the TLS connections to these hosts.
When `egress` lists at least one host, every actor gets a bundle of the gateway's certificate authority and the public ones, and `SSL_CERT_FILE` points at it: see [Network access](actor-template.md#network-access).
An actor's egress is fixed when it first runs, so a change to `egress` applies to new actors only.

#### Egress credentials

An `egress` rule can carry a credential, such as an API key.
Agent Substrate's egress gateway puts it in a header of the requests to that host, so the key never enters the actor:

```yaml
      egress:
      - host: llm-gateway.example
        credential:
          header: Authorization
          prefix: "Bearer "
          secretKeyRef:
            name: llm-token
            key: token
```

`header` defaults to `Authorization`, and `prefix`, with its trailing space, goes before the key.
The gateway replaces a header only if the request already carries it, so a step sends a placeholder, for example `Authorization: placeholder`.
A request without the header goes out without the key.

The Secret is read from the namespace of the workflow, so each namespace that uses the rule needs its own Secret of that name.
Agent Substrate's credential provider reads the Secret, not Argo, so the workflow controller and argo-agent need no access to it.
To let the credential provider read it:

1. Install Agent Substrate with its Kubernetes Secrets credential provider, `--credential-provider='{"name":"k8s.io"}'`.
   Its installer lets the provider `get` the Secrets of every namespace: replace that ClusterRoleBinding with a RoleBinding in each namespace it serves to narrow it.
2. Let the atespace use the Secrets of the namespace of the same name, in the ConfigMap `k8s-credential-provider-namespace-policy` in `ate-system`.
   It grants nothing by default.
   Set `secretSelector`, and label the Secret to match, or the atespace can use every Secret in the namespace:

    ```yaml
    data:
      namespace-policy.yaml: |
        policies:
        - atespace: team-a
          allowedNamespaces:
          - team-a
          secretSelector:
            matchLabels:
              example.com/actor-egress: "true"
    ```

If the Secret is missing or not granted, the gateway answers a request that carries the header with 403, and with 500 if Agent Substrate has no credential provider.
The step sees that answer: the workflow controller does not check the Secret.

Every actor step in a namespace that has the Secret can use the key against that host, for anything the key allows, without seeing it.
So give the key only the permissions that those steps need, and list only a host that does not return request headers in its responses, because a step could read the key there.
The key is hidden from the code in an actor, not from everyone who can create workflows: a workflow in the same namespace can mount the Secret in a pod step, unless you [restrict workflows](workflow-restrictions.md).
A new value in the Secret reaches existing actors too, but a change to the rule applies to new actors only: to revoke a key, revoke it at its issuer, or delete the Secret.

#### Artifact stores

Whoever can write the artifact repository configuration of a namespace, its `artifact-repositories` ConfigMap, chooses an S3 endpoint that the actors of that namespace can reach.

## How the workflow controller calls Agent Substrate

The workflow controller does not call Agent Substrate when it starts or reads its configuration.
It calls Agent Substrate from a pool of its own goroutines, never while it reconciles a workflow, so a slow or unreachable Agent Substrate holds up actor steps only, not pod steps or workflows without actor steps.
While Agent Substrate is unreachable, actor steps wait in `Pending`, and the workflow controller tries again with backoff, until Agent Substrate answers or the step's `pendingTimeout` or `timeout` fails it.

Each workflow with actor steps gets an argo-agent pod, as for HTTP templates, which also serves the workflow's actors on port 8080.
With `disableAgentPodCreation` set in the `workflow-controller-configmap`, the workflow controller creates no argo-agent pod, so actor steps error at once, ending in the `Error` phase, and say why.
argo-agent keeps running while the workflow waits, for example for an approval, and until the workflow's actors are deleted or released.

The workflow controller looks at an actor step again one second after each call to Agent Substrate returns, or after `DEFAULT_REQUEUE_TIME` if the call failed, whatever `COMPLETED_REQUEUE_TIME_MS` is.
After an actor step finishes, the workflow moves on at its next reconciliation, which can be up to `DEFAULT_REQUEUE_TIME` later.
To shorten that wait, set the [`COMPLETED_REQUEUE_TIME_MS`](environment-variables.md#completed_requeue_time_ms) environment variable on the workflow controller, for example to `1000` for one second.
`COMPLETED_REQUEUE_TIME_MS` is an opt-in prototype, and applies to every workflow, not only to those with actor steps.

## RBAC

* The workflow controller needs `get` on the Service `argo-agents` in each namespace that runs actor steps, which the manifest in [Preparing a namespace](#preparing-a-namespace) grants and the install manifests do not.
  It also needs `patch` on `workflowtasksets/status`, which the install manifests grant: without it, a retried actor step stays `Pending`.
* argo-agent runs as the workflow's ServiceAccount, which needs:
    * `get`, `list` and `watch` on WorkflowTaskSets, and `patch` on `workflowtasksets/status`;
    * `create`, `get`, `list`, `watch` and `patch` on WorkflowTaskResults;
    * `get` on every Secret that holds the S3 access keys of an actor step's artifacts: the artifact repository's, and those of artifacts with an S3 location of their own.

  A step whose Secret argo-agent can't read errors when argo-agent hands it out.

## Security

argo-agent accepts on its actor port, 8080, only the tokens that Agent Substrate's egress gateway adds to the requests of an actor.
Each token is short-lived, names the actor, and is issued for one workflow's argo-agent, which checks it against the issuer's keys and against the workflow's namespace.
argo-agent hands a step only to the actor it was meant for, and keeps only the outputs the template declares.
The hop from the egress gateway to argo-agent is plain HTTP inside the cluster.

From Agent Substrate v1.1.0, workers send traffic only to the egress gateway and to DNS, so actors reach argo-agent only through the gateway.
If your CNI enforces NetworkPolicy, you can also admit only your egress gateway to argo-agent's actor port in each namespace that runs actor steps.
This NetworkPolicy admits Agent Substrate's default egress gateway; its namespace and pod labels depend on the gateway you install:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: argo-agents
spec:
  podSelector:
    matchLabels:
      workflows.argoproj.io/actor-agent: "true"
  policyTypes:
    - Ingress
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: ate-system
          podSelector:
            matchLabels:
              app: atenet-egress
      ports:
        - port: 8080
          protocol: TCP
```

Any pod creator in a namespace that runs actor steps can pose as that namespace's argo-agent: the namespace is the tenant boundary.

## Actor cleanup

The workflow controller adds the `workflows.argoproj.io/actors` finalizer to a workflow that runs actor steps.
It removes it once the workflow has completed, or is being deleted, and it has deleted or released the workflow's actors.
While Agent Substrate is unreachable or refuses to delete an actor, the finalizer stays, and the workflow controller logs a warning, records a Warning event on the workflow, and tries again later.

If the workflow controller can't remove the finalizer, for example because you removed `actors` from the `workflow-controller-configmap`, remove it by hand as a last resort.
First find its index in the workflow's finalizers:

```bash
kubectl get workflow my-workflow -o jsonpath='{.metadata.finalizers}'
```

Then remove it, here at index 0; the `test` operation makes the patch fail if another finalizer is at that index:

```bash
kubectl patch workflow my-workflow --type json -p '[{"op": "test", "path": "/metadata/finalizers/0", "value": "workflows.argoproj.io/actors"}, {"op": "remove", "path": "/metadata/finalizers/0"}]'
```

This leaves the workflow's actors in Agent Substrate: delete them there, for example with `kubectl ate delete actor`.
`status.actors` names them: those whose state is neither `Deleted` nor `Released`.

## Upgrading and rolling back

When you upgrade Argo Workflows from a version without actor templates, update its CRDs before the workflow controller, or together with it.
Helm does not update the CRDs in a chart's `crds` directory on `helm upgrade`, so apply them yourself if your chart keeps them there.
With older CRDs, the Kubernetes API server drops the fields it does not know, such as a WorkflowTaskSet's `spec.actorDispatch`, without which argo-agent hands no step to an actor.

Upgrade Agent Substrate to v1.1.0 or later before you turn actor templates on: the workflow controller sends requests that Agent Substrate v1.0 refuses.
Follow Agent Substrate's [upgrade guide](https://github.com/agent-substrate/substrate/blob/v1.1.0/docs/guides/upgrade.md).
An actor suspended before an in-place upgrade of Agent Substrate can resume with its files but without its memory and running processes, and Argo can't detect it.
So let workflows with actor steps finish, or stop them, before you upgrade Agent Substrate in place.

A version of the workflow controller without actor templates does not start while `actors` is in the `workflow-controller-configmap`, and never removes the `workflows.argoproj.io/actors` finalizer.
So before you roll back to one:

1. Delete the workflows that ran actor steps, or let them complete, and wait until their finalizers are gone.
2. Remove `actors` from the `workflow-controller-configmap`.
   Do this second: without it, the workflow controller can't delete actors.

After the rollback, you can't delete a workflow that still has the finalizer until you remove it by hand, as in [Actor cleanup](#actor-cleanup).
