Description: Give up on a workflow's actors with the `workflows.argoproj.io/actors-abandon` annotation (beta)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: General
Issues: 00000

A workflow with actor templates keeps the `workflows.argoproj.io/actors` finalizer until its actors are deleted, so it cannot be deleted while Agent Substrate is unreachable, `actors` is removed from the configuration, or its namespace is mapped to another atespace.
Annotate it `workflows.argoproj.io/actors-abandon: "true"` to remove the finalizer without calling Agent Substrate: its actors are left there, and a Warning event on the workflow names them so you can delete them yourself.
On a running workflow, the annotation takes effect once the workflow has completed or is being deleted.
