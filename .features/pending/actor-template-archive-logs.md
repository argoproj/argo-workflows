Description: Archive the logs of actor steps (beta)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: General
Issues: 17931

`archiveLogs` now applies to actor steps as to pod steps, from the template, the workflow or the artifact repository, instead of being refused or ignored.
The executor in the actor saves the step's combined stdout and stderr through a pre-signed URL from argo-agent, as the node's `main-logs` artifact, also when the step fails or reaches its `timeout`.
The UI shows a finished actor step's archived logs, and `argo logs` says how to fetch them with `argo cp`, since actor steps have no live logs.
