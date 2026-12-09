Description: Give actor steps their S3 artifacts by pre-signed URL (experimental, not yet functional)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: General
Issues: 00000

argo-agent now gives an actor step its S3 input and output artifacts as pre-signed URLs, so no credential enters the actor, and records their real S3 locations in the step's result.
URLs are signed with the store's access keys from Secrets and are valid for `--actor-signed-url-lifetime` (6h by default) or until the step's deadline plus its grace period, whichever is sooner.
Other artifact stores, IRSA, workload identity and `useSDKCreds` fail the step with a message saying they are not implemented yet, and an artifact repository's `archiveLogs` adds a warning to the node message, as actor step logs are not archived.
The controller does not dispatch actor steps yet, so nothing uses it.
