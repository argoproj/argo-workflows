Description: Check actor templates against their field policy at lint and submit (experimental)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: General
Issues: 00000

Actor templates are not yet functional.
Validation now checks each actor template against a policy that says, for every template and workflow field, whether an actor step honours it, gives it an actor meaning, refuses it, or refuses it as not implemented yet.
It also checks how a step creates or reuses its actor, that images are pinned by digest, and that a literal actor key some step reuses is created by some step.
Until an actor runtime can be configured, the Argo Server and the workflow controller refuse every actor template with `actor templates are not available: the workflow controller has no actor runtime configured`.
