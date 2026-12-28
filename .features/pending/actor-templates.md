Description: Add the API and validation of `actor` templates, for steps that run in Agent Substrate actors (beta, not complete: they can't run)
Authors: [Riccardo Capraro](https://github.com/ricCap), [Alan Clucas](https://github.com/Joibel)
Component: General
Issues: 17931

This adds the API of `actor` templates, `spec.actorGC` and `status.actors`, and `argo lint` checks templates that use them.
The feature is not complete, and can't be used: the workflow controller can't run actor steps, so it refuses every actor template, even one that `argo lint` accepted.
Don't add an `actor` template to a WorkflowTemplate that other workflows use: every workflow that references it with `workflowTemplateRef` then fails, even if it doesn't run the `actor` template.
A CronWorkflow with an `actor` template starts no workflows, and reports a `SpecError` condition.
An `actor` template is for a command or a script that runs in an Agent Substrate actor, a long-lived sandbox, instead of a pod.
Steps or DAG tasks with the same `key` are for one actor, whose memory, processes and files they share.
