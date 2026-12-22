Description: Add the API and validation of `actor` templates, for steps that run in long-lived actors (beta, not complete: they can't run yet)
Authors: [Riccardo Capraro](https://github.com/ricCap), [Alan Clucas](https://github.com/Joibel)
Component: General
Issues: 17931

An `actor` template describes a step that runs in a long-lived actor, which keeps its memory, files and processes between steps, instead of in a pod.
This adds the `actor` template field, `spec.actorGC` and `status.actors` to the API, and `argo lint` checks templates that use them.
This feature is not complete yet, and can't be used: the workflow controller can't run actor steps, so it fails every workflow with an actor template, even one that `argo lint` accepted.
