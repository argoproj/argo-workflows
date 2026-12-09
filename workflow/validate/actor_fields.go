package validate

// actorFieldPolicy says how validation treats one field that can reach an
// actor step. Every such field has a decision: it works as for a pod step,
// has a documented actor meaning, or is refused with a message naming it.
// "Accepted, stored, and does nothing" is not one.
type actorFieldPolicy struct {
	// refused is true for a field an actor step refuses.
	refused bool
	// rule is the generic check that refuses it, or "" when a check of its
	// own does.
	rule string
}

// Generic checks that enforce a policy entry.
const (
	// ruleTemplateType: one type per template (validateTemplateType).
	ruleTemplateType = "type"
	// ruleE10: refused on an actor template when set (checkActorTemplateFields).
	ruleE10 = "E10"
)

// allowed is a field that works for an actor step, as for a pod step or with
// its documented actor meaning.
func allowed() actorFieldPolicy { return actorFieldPolicy{} }

// refused is a field an actor step refuses, by the generic rule given, or by
// a check of its own.
func refused(rule ...string) actorFieldPolicy {
	p := actorFieldPolicy{refused: true}
	if len(rule) > 0 {
		p.rule = rule[0]
	}
	return p
}

// actorFieldPolicies is the field policy for actor steps, keyed by Go type
// name and JSON field path. TestActorFieldPolicyCoversEveryField fails when
// a field of Template, ActorTemplate or WorkflowSpec has no entry, so no new
// field reaches an actor step without a decision. Entries for a part of a
// field (a path with more than one element) record a policy that differs
// from the field's own.
//
// Workflow-level and defaulted fields have a pod scope: they apply to pod
// steps and argo-agent only. Pod-only fields that templateDefaults or the
// controller's workflowDefaults merge into an actor template are skipped for
// that template, not refused, so the template checks run on the template as
// written.
var actorFieldPolicies = map[string]actorFieldPolicy{
	// Fields on the actor template.
	"Template.name":                         allowed(),
	"Template.inputs":                       allowed(),
	"Template.inputs.artifacts":             allowed(), // s3 only
	"Template.outputs":                      allowed(),
	"Template.outputs.artifacts":            allowed(), // s3 only
	"Template.nodeSelector":                 refused(ruleE10),
	"Template.affinity":                     refused(ruleE10),
	"Template.metadata":                     refused(ruleE10),
	"Template.daemon":                       refused(ruleE10),
	"Template.steps":                        refused(ruleTemplateType),
	"Template.container":                    refused(ruleTemplateType),
	"Template.containerSet":                 refused(ruleTemplateType),
	"Template.script":                       refused(ruleTemplateType),
	"Template.resource":                     refused(ruleTemplateType),
	"Template.dag":                          refused(ruleTemplateType),
	"Template.suspend":                      refused(ruleTemplateType),
	"Template.data":                         refused(ruleTemplateType),
	"Template.http":                         refused(ruleTemplateType),
	"Template.plugin":                       refused(ruleTemplateType),
	"Template.volumes":                      refused(ruleE10),
	"Template.initContainers":               refused(ruleE10),
	"Template.sidecars":                     refused(ruleE10),
	"Template.archiveLocation":              allowed(), // s3 only
	"Template.archiveLocation.archiveLogs":  refused(),
	"Template.activeDeadlineSeconds":        allowed(),
	"Template.retryStrategy":                allowed(),
	"Template.retryStrategy.affinity":       refused(),
	"Template.parallelism":                  refused(ruleE10),
	"Template.failFast":                     refused(ruleE10),
	"Template.tolerations":                  refused(ruleE10),
	"Template.schedulerName":                refused(ruleE10),
	"Template.priorityClassName":            refused(ruleE10),
	"Template.serviceAccountName":           refused(ruleE10),
	"Template.automountServiceAccountToken": allowed(),
	"Template.executor":                     refused(ruleE10),
	"Template.hostAliases":                  refused(ruleE10),
	"Template.securityContext":              refused(ruleE10),
	"Template.podSpecPatch":                 refused(ruleE10),
	"Template.metrics":                      allowed(),
	"Template.synchronization":              allowed(),
	"Template.memoize":                      refused(),
	"Template.timeout":                      allowed(),
	"Template.annotations":                  allowed(),
	"Template.pendingTimeout":               allowed(),
	"Template.podResources":                 refused(ruleE10),
	"Template.resourceClaims":               refused(ruleE10),
	"Template.pool":                         refused(ruleE10),
	"Template.actor":                        allowed(),

	"ActorTemplate.key":                   allowed(),
	"ActorTemplate.forkFrom":              allowed(),
	"ActorTemplate.image":                 allowed(),
	"ActorTemplate.command":               allowed(),
	"ActorTemplate.args":                  allowed(),
	"ActorTemplate.workingDir":            allowed(),
	"ActorTemplate.source":                allowed(),
	"ActorTemplate.env":                   allowed(),
	"ActorTemplate.env.valueFrom":         refused(),
	"ActorTemplate.resources":             allowed(),
	"ActorTemplate.resources.unsupported": refused(), // anything but cpu and memory

	// Workflow spec fields.
	"WorkflowSpec.templates":                    allowed(),
	"WorkflowSpec.entrypoint":                   allowed(),
	"WorkflowSpec.arguments":                    allowed(),
	"WorkflowSpec.serviceAccountName":           allowed(), // pods and argo-agent
	"WorkflowSpec.automountServiceAccountToken": allowed(), // pods and argo-agent
	"WorkflowSpec.executor":                     allowed(), // pods and argo-agent
	"WorkflowSpec.volumes":                      allowed(),
	"WorkflowSpec.volumeClaimTemplates":         allowed(),
	"WorkflowSpec.parallelism":                  allowed(),
	"WorkflowSpec.artifactRepositoryRef":        allowed(), // s3 only, checked once resolved
	"WorkflowSpec.suspend":                      allowed(),
	"WorkflowSpec.nodeSelector":                 allowed(),
	"WorkflowSpec.affinity":                     allowed(),
	"WorkflowSpec.tolerations":                  allowed(),
	"WorkflowSpec.imagePullSecrets":             allowed(),
	"WorkflowSpec.hostNetwork":                  allowed(),
	"WorkflowSpec.dnsPolicy":                    allowed(),
	"WorkflowSpec.dnsConfig":                    allowed(),
	"WorkflowSpec.onExit":                       allowed(),
	"WorkflowSpec.ttlStrategy":                  allowed(),
	"WorkflowSpec.activeDeadlineSeconds":        allowed(),
	"WorkflowSpec.priority":                     allowed(),
	"WorkflowSpec.schedulerName":                allowed(),
	"WorkflowSpec.podGC":                        allowed(), // pods only; actors are deleted at completion
	"WorkflowSpec.podPriorityClassName":         allowed(),
	"WorkflowSpec.hostAliases":                  allowed(),
	"WorkflowSpec.securityContext":              allowed(),
	"WorkflowSpec.podSpecPatch":                 allowed(),
	"WorkflowSpec.podDisruptionBudget":          allowed(),
	"WorkflowSpec.metrics":                      allowed(),
	"WorkflowSpec.shutdown":                     allowed(),
	"WorkflowSpec.workflowTemplateRef":          allowed(),
	"WorkflowSpec.synchronization":              allowed(),
	"WorkflowSpec.volumeClaimGC":                allowed(),
	"WorkflowSpec.retryStrategy":                allowed(),
	"WorkflowSpec.podMetadata":                  allowed(),
	"WorkflowSpec.templateDefaults":             allowed(), // pod-only fields are skipped for actor templates
	"WorkflowSpec.templateDefaults.actor":       refused(),
	"WorkflowSpec.archiveLogs":                  refused(),
	"WorkflowSpec.hooks":                        allowed(),
	"WorkflowSpec.workflowMetadata":             allowed(),
	"WorkflowSpec.artifactGC":                   allowed(),
	"WorkflowSpec.executorPlugins":              allowed(),
	"WorkflowSpec.podResources":                 allowed(),
	"WorkflowSpec.resourceClaims":               allowed(),
	"WorkflowSpec.actorGC":                      allowed(), // OnWorkflowCompletion or Retain
}
