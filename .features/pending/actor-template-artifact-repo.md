Description: Refuse a non-S3 artifact repository for actor steps (experimental, not yet usable)
Authors: [Riccardo Capraro](https://github.com/ricCap)
Component: General
Issues: 00000

Groundwork for actor templates, which are not yet functional: validation still refuses every template with `actor:`.
Once actor templates run, a workflow whose actor steps have artifacts fails at its first reconcile when its artifact repository is not S3, or when its endpoint is also an admin egress host.
