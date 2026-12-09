Description: Add the API types of actor templates, which validation refuses until they are implemented (experimental)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: General
Issues: 00000

Actor templates will run a step in an Agent Substrate actor, which keeps its memory, files and processes from one step to the next, instead of in a pod.
This release adds only their API: `actor` on a template, `spec.actorGC`, `status.actors`, a node's `actorTask` and a task set's `spec.actorDispatch`.
They are not yet functional, so lint, submit and the controller refuse every template with `actor:` with `actor templates are not implemented yet`.
