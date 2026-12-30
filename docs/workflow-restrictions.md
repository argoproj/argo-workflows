# Workflow Restrictions

## Introduction

As the administrator of the controller, you may want to limit which types of Workflows your users can run.
Workflow Restrictions allow you to set requirements for all Workflows.

## Available Restrictions

* `templateReferencing: Strict`: Only process Workflows using `workflowTemplateRef`. You can use this to require usage of WorkflowTemplates, disallowing arbitrary Workflow execution.
* `templateReferencing: Secure`: Same as `Strict` _plus_ enforce that a referenced WorkflowTemplate hasn't changed between operations. If a running Workflow's underlying WorkflowTemplate changes, the Workflow will error out.

## Allowed Workflow Fields Under `templateReferencing`

When `templateReferencing` is set to `Strict` or `Secure`, the submitted `Workflow` may only set fields that are explicitly allowed on top of the referenced `WorkflowTemplate`. Any other field present on the submission is rejected and the Workflow errors out.

This prevents users from overriding security-sensitive fields defined in the `WorkflowTemplate` (such as `serviceAccountName`, `securityContext`, `volumes`, `hostNetwork`, `podSpecPatch`, or injecting additional `templates`) via their submission.

The allow-listed fields are:

* `arguments`
* `entrypoint`
* `shutdown`
* `suspend`
* `startSuspended`
* `activeDeadlineSeconds`
* `priority`
* `ttlStrategy`
* `podGC`
* `volumeClaimGC`
* `archiveLogs`
* `workflowMetadata`
* `workflowTemplateRef`
* `metrics`
* `artifactGC`

All other fields on the submitted `Workflow` spec must be defined on the referenced `WorkflowTemplate` instead.

A parameter in `arguments.parameters` may only use `valueFrom.configMapKeyRef` if it names the same ConfigMap and key that the WorkflowTemplate gives that parameter.
If the WorkflowTemplate does not set the parameter, the ConfigMap and key from the workflow defaults apply instead.
When both set the parameter, the WorkflowTemplate wins, so restating the ConfigMap and key from the workflow defaults is rejected.
Any other `valueFrom.configMapKeyRef` puts the Workflow in `Error`.
Overriding a parameter with a plain `value` is still allowed.

!!! Warning "Parameters are substituted as raw text"
    Submitters can still set `arguments` under `Strict` and `Secure`.
    A parameter that a WorkflowTemplate interpolates into `podSpecPatch`, `serviceAccountName`, `script.source` or `resource.manifest` is substituted as raw text, so its value can change the pod, its service account, the script or the resource that the template creates.
    As the template author, treat such parameters as untrusted input, or don't interpolate them into those fields.

### Extending the Allow-List

You can add fields to the allow-list with the `WORKFLOW_USER_OVERRIDE_ALLOWLIST` [environment variable](environment-variables.md) on the Controller.
Set it to a comma-separated list of `WorkflowSpec` field names, using the YAML/JSON names you would write in a `Workflow`, for example `WORKFLOW_USER_OVERRIDE_ALLOWLIST=podSpecPatch,volumes`.

Use this when you have decided that a normally-blocked field is safe for submitters to override in your environment.
An unknown field name fails the Controller at startup rather than being silently ignored, so typos are surfaced.

The nested `artifactGC.podSpecPatch`, `artifactGC.serviceAccountName`, and `artifactGC.podMetadata` fields remain blocked and are not relaxed by this variable.
The `valueFrom.configMapKeyRef` rule for `arguments.parameters` above is not relaxed by this variable either.

## Setting Workflow Restrictions

You can add `workflowRestrictions` in the [`workflow-controller-configmap`](./workflow-controller-configmap.yaml).

For example, to specify that Workflows may only run with `workflowTemplateRef`:

```yaml
# This file describes the config settings available in the workflow controller configmap
apiVersion: v1
kind: ConfigMap
metadata:
  name: workflow-controller-configmap
data:
  workflowRestrictions: |
    templateReferencing: Strict
```
