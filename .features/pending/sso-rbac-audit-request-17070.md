Description: Add the gRPC method, namespace and name to the Argo Server's audit log entry.
Authors: [Oskar Wnuczynski](https://github.com/wnushynsky)
Component: General
Issues: 17070

Argo Server's audit log entries `selected SSO RBAC service account for user`, `selected header RBAC service account for user` and `using the default service account for user` now record what the user asked to do.
So does `failed to perform RBAC authorization`, which is logged when no service account can be used for the user.
They carry `grpcMethod` and, when the request has them, `namespace`, `name` and `uid`.
Creates and updates carry the `name` of the object in the request body, or its `generateName` when it has no name, and a created workflow also carries its `workflowTemplateRef` and that reference's `clusterScope`.
Submission from a WorkflowTemplate, ClusterWorkflowTemplate or CronWorkflow carries `resourceKind` and `resourceName` instead of `name`.
Sync limit requests carry `syncType`, `cmName` and `key` instead of `name`.
Artifact requests are plain HTTP, so their entries have no `grpcMethod`.
The entry is written before the request runs, so it shows who asked to stop or delete which workflow, not whether it happened.
