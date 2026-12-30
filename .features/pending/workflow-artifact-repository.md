Description: Configure artifact repositories with the WorkflowArtifactRepository kind
Authors: [Tim Collins](https://github.com/tico24)
Component: General
Issues: 17696

A WorkflowArtifactRepository holds one artifact repository, using the same fields as `artifactRepository` in the `workflow-controller-configmap`.
Refer to one from a workflow with `artifactRepositoryRef.name`, which looks in the workflow's namespace and then the controller's namespace.
A workflow without `artifactRepositoryRef` uses the first of these that exists.
A WorkflowArtifactRepository named `default` in the workflow's namespace.
The `artifact-repositories` config map in the workflow's namespace, using the key in its `workflows.argoproj.io/default-artifact-repository` annotation.
The WorkflowArtifactRepository in the controller's namespace that `artifactRepositoryRef.name` in the `workflow-controller-configmap` names, if you set one.
`artifactRepository` in the `workflow-controller-configmap`.
Artifact repository config maps, `artifactRepositoryRef.configMap`, `artifactRepositoryRef.key` and `artifactRepository` in the `workflow-controller-configmap` are deprecated and still work.
`argo convert` converts artifact repository config maps and `artifactRepositoryRef` keys to WorkflowArtifactRepositories.
The workflow controller and Argo Server need `get` on `workflowartifactrepositories`, which the install manifests grant.
