Description: Add the gRPC method, namespace and name to the Argo Server's audit log entry.
Authors: [Oskar Wnuczynski](https://github.com/wnushynsky)
Component: General
Issues: 17070

Argo Server's audit log entry `selected SSO RBAC service account for user` or `using the default service account for user` now records what the user asked to do.
It carries `grpcMethod` and the request's `namespace` and `name` when the request has them.
Submission from a template does not carry `name` but instead `resourceName` and `resourceKind`.
Use it to see who submitted, stopped or deleted which workflow.
