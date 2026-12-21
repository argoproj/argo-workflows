Description: Add the API and validation of `actor` templates, for steps that run in long-lived actors (beta; the workflow controller does not run them)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: General
Issues: 17931

An `actor` template describes a step that runs in a long-lived actor, which keeps its memory, files and processes between steps, instead of in a pod.
This adds the `actor` template field, `spec.actorGC` and `status.actors` to the API, and `argo lint` checks templates that use them.
The workflow controller has no actor runtime, so it fails every workflow with an actor template.
