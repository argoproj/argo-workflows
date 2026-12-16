package validate

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

const actorImage = "my/agent@sha256:0000000000000000000000000000000000000000000000000000000000000000"

const errNoActorRuntime = "actor templates are not available: the workflow controller has no actor runtime configured (actors.substrate in workflow-controller-configmap)"

// actorWorkflow returns a valid workflow in namespace team-a whose entrypoint
// runs "create", which creates the actor of key "repo", then "agent", which
// reuses it.
func actorWorkflow() *wfv1.Workflow {
	return &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "actor-", Namespace: "team-a"},
		Spec: wfv1.WorkflowSpec{
			Entrypoint: "main",
			Templates: []wfv1.Template{
				{Name: "main", Steps: []wfv1.ParallelSteps{
					{Steps: []wfv1.WorkflowStep{{Name: "create", Template: "create"}}},
					{Steps: []wfv1.WorkflowStep{{Name: "agent", Template: "agent"}}},
				}},
				{Name: "create", Actor: &wfv1.ActorTemplate{Key: "repo", Image: actorImage, Command: []string{"sh", "-c", "true"}}},
				{Name: "agent", Actor: &wfv1.ActorTemplate{Key: "repo", Command: []string{"sh", "-c", "true"}}},
			},
		},
	}
}

// tmplNamed returns the template of wf named name.
func tmplNamed(wf *wfv1.Workflow, name string) *wfv1.Template {
	for i := range wf.Spec.Templates {
		if wf.Spec.Templates[i].Name == name {
			return &wf.Spec.Templates[i]
		}
	}
	panic("no template " + name)
}

// actorRuntime is a configured runtime that maps namespace team-a, with caps
// of 4 CPUs and 8Gi.
func actorRuntime() *ActorRuntimeInfo {
	return &ActorRuntimeInfo{
		Configured: true,
		Namespaces: map[string]ActorNamespaceLimits{
			"team-a": {ActorLimit: config.ActorLimit{Max: config.ActorSize{CPU: new(resource.MustParse("4")), Memory: new(resource.MustParse("8Gi"))}}},
		},
	}
}

func submitOpts() Opts {
	return Opts{Submit: true, ActorRuntime: actorRuntime()}
}

func validateActor(t *testing.T, wf *wfv1.Workflow, wfDefaults *wfv1.Workflow, opts Opts) error {
	t.Helper()
	return Workflow(logging.TestContext(t.Context()), wftmplGetter, cwftmplGetter, wf, wfDefaults, opts)
}

// setNonZero sets v, a settable value, to a value that is not its zero
// value.
func setNonZero(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		key := reflect.New(v.Type().Key()).Elem()
		setNonZero(key)
		m.SetMapIndex(key, reflect.New(v.Type().Elem()).Elem())
		v.Set(m)
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Struct:
		setNonZero(v.Field(0))
	default:
		panic("setNonZero: unsupported kind " + v.Kind().String())
	}
}

// setField sets the field of s, a pointer to a struct, whose JSON name is
// name, to a non-zero value.
func setField(s any, name string) {
	v := reflect.ValueOf(s).Elem()
	for i := range v.NumField() {
		if jsonFieldName(v.Type().Field(i)) == name {
			setNonZero(v.Field(i))
			return
		}
	}
	panic("no field " + name)
}

// policyFields returns the fields of typeName whose policy has rule.
func policyFields(typeName, rule string) []string {
	var fields []string
	for key, p := range actorFieldPolicies {
		typ, field, _ := strings.Cut(key, ".")
		if typ == typeName && !strings.Contains(field, ".") && p.rule == rule {
			fields = append(fields, field)
		}
	}
	slices.Sort(fields)
	return fields
}

// actorCase is a change to actorWorkflow and the error it must cause.
type actorCase struct {
	mutate func(wf *wfv1.Workflow)
	err    string
}

// actorPolicyCases has a case for each refused entry of actorFieldPolicies
// that isn't checked by a generic rule (see
// TestActorFieldPolicyRejectionsHaveCases).
var actorPolicyCases = map[string]actorCase{
	"Template.memoize": {
		func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").Memoize = &wfv1.Memoize{Key: "k", MaxAge: "1h", Cache: &wfv1.Cache{ConfigMap: &apiv1.LocalObjectReference{Name: "c"}}}
		},
		"templates.agent.memoize is not implemented yet for actor templates",
	},
	"ActorTemplate.env.valueFrom": {
		func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").Actor.Env = []apiv1.EnvVar{{Name: "TOKEN", ValueFrom: &apiv1.EnvVarSource{SecretKeyRef: &apiv1.SecretKeySelector{Key: "t"}}}}
		},
		"templates.agent.actor.env[0].valueFrom is not supported for actor templates: the sandbox holds no credentials",
	},
	"ActorTemplate.resources.unsupported": {
		func(wf *wfv1.Workflow) {
			tmplNamed(wf, "create").Actor.Resources.Limits = apiv1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
		},
		"templates.create.actor.resources: only cpu and memory are supported for actor templates, found nvidia.com/gpu",
	},
	"Template.retryStrategy.affinity": {
		func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").RetryStrategy = &wfv1.RetryStrategy{Limit: new(intstr.FromInt32(3)), Affinity: &wfv1.RetryAffinity{}}
		},
		"templates.agent.retryStrategy.affinity is not supported for actor templates",
	},
	"WorkflowSpec.templateDefaults.actor": {
		func(wf *wfv1.Workflow) {
			wf.Spec.TemplateDefaults = &wfv1.Template{Actor: &wfv1.ActorTemplate{Image: actorImage}}
		},
		"spec.templateDefaults.actor is not supported: set actor fields on each template",
	},
}

// TestActorFieldPolicyCoversEveryField fails when a field that can reach an
// actor step has no policy entry, so every new field gets a decision, and
// when an entry names a field that doesn't exist.
func TestActorFieldPolicyCoversEveryField(t *testing.T) {
	fields := map[string]bool{}
	for _, v := range []any{wfv1.Template{}, wfv1.ActorTemplate{}, wfv1.WorkflowSpec{}} {
		typ := reflect.TypeOf(v)
		for f := range typ.Fields() {
			name := jsonFieldName(f)
			require.NotEmpty(t, name, "%s.%s has no JSON name", typ.Name(), f.Name)
			key := typ.Name() + "." + name
			fields[key] = true
			assert.Contains(t, actorFieldPolicies, key, "%s has no actor field policy: add it to actorFieldPolicies in actor_fields_test.go", key)
		}
	}
	for key := range actorFieldPolicies {
		typ, path, _ := strings.Cut(key, ".")
		field, _, _ := strings.Cut(path, ".")
		assert.True(t, fields[typ+"."+field], "actor field policy %s names a field that doesn't exist", key)
	}
}

// TestActorFieldPolicyRejectionsHaveCases checks that every refused entry
// has a validation case: pod field and template type entries are tested
// generically, the others by actorPolicyCases.
func TestActorFieldPolicyRejectionsHaveCases(t *testing.T) {
	for key, p := range actorFieldPolicies {
		if p.refused && p.rule == "" {
			assert.Contains(t, actorPolicyCases, key, "%s is refused but has no case in actorPolicyCases", key)
		}
	}
}

func TestActorPolicyCases(t *testing.T) {
	for key, c := range actorPolicyCases {
		t.Run(key, func(t *testing.T) {
			wf := actorWorkflow()
			c.mutate(wf)
			assert.ErrorContains(t, validateActor(t, wf, nil, submitOpts()), c.err)
		})
	}
}

// TestActorPodFields checks that validation refuses the fields whose policy is
// rulePodField, and no others, as pod fields.
func TestActorPodFields(t *testing.T) {
	assert.ElementsMatch(t, policyFields("Template", rulePodField), slices.Collect(maps.Keys(actorPodFields)))
}

// TestActorTemplateRejectedFields sets each pod field on an actor template.
func TestActorTemplateRejectedFields(t *testing.T) {
	fields := policyFields("Template", rulePodField)
	require.NotEmpty(t, fields)
	for _, name := range fields {
		t.Run(name, func(t *testing.T) {
			wf := actorWorkflow()
			setField(tmplNamed(wf, "agent"), name)
			assert.ErrorContains(t, validateActor(t, wf, nil, submitOpts()), "templates.agent."+name+" is not supported for actor templates")
		})
	}
}

// TestActorTemplateOtherTypes sets each other template type beside actor.
func TestActorTemplateOtherTypes(t *testing.T) {
	fields := policyFields("Template", ruleTemplateType)
	require.Len(t, fields, 10)
	for _, name := range fields {
		t.Run(name, func(t *testing.T) {
			wf := actorWorkflow()
			setField(tmplNamed(wf, "agent"), name)
			assert.ErrorContains(t, validateActor(t, wf, nil, submitOpts()), "multiple template types specified")
		})
	}
}

// TestActorStepResult refers to an actor step's outputs.result, which an
// actor step has as a pod step does.
func TestActorStepResult(t *testing.T) {
	wf := actorWorkflow()
	main := tmplNamed(wf, "main")
	main.Outputs.Parameters = []wfv1.Parameter{{Name: "result", ValueFrom: &wfv1.ValueFrom{Parameter: "{{steps.agent.outputs.result}}"}}}
	require.NoError(t, validateActor(t, wf, nil, submitOpts()))
}

// TestActorTemplateChecks has a case per static check not in
// actorPolicyCases.
func TestActorTemplateChecks(t *testing.T) {
	for name, c := range map[string]actorCase{
		"command": {
			func(wf *wfv1.Workflow) { tmplNamed(wf, "agent").Actor.Command = nil },
			"templates.agent.actor.command is required",
		},
		"image": {
			func(wf *wfv1.Workflow) { tmplNamed(wf, "agent").Actor.Key = "" },
			"templates.agent.actor.image is required when the step has neither actor.key nor actor.forkFrom",
		},
		"resources without image": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").Actor.Resources.Limits = apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("1")}
			},
			"templates.agent.actor.resources can only be set with actor.image: the size is fixed when the actor is created",
		},
		"resources on a fork": {
			func(wf *wfv1.Workflow) {
				a := tmplNamed(wf, "agent").Actor
				a.Key, a.ForkFrom = "", "repo"
				a.Resources.Requests = apiv1.ResourceList{apiv1.ResourceMemory: resource.MustParse("1Gi")}
			},
			"templates.agent.actor.resources can only be set with actor.image",
		},
		"forkFrom with image": {
			func(wf *wfv1.Workflow) {
				a := tmplNamed(wf, "agent").Actor
				a.Key, a.ForkFrom, a.Image = "copy", "repo", actorImage
			},
			"templates.agent.actor.image cannot be used with actor.forkFrom: a fork copies its source's image",
		},
		"forkFrom equal to key": {
			func(wf *wfv1.Workflow) { tmplNamed(wf, "agent").Actor.ForkFrom = "repo" },
			"templates.agent.actor.forkFrom must differ from actor.key",
		},
		"image without digest": {
			func(wf *wfv1.Workflow) { tmplNamed(wf, "create").Actor.Image = "alpine:3.24" },
			`templates.create.actor.image "alpine:3.24" must be pinned by digest, for example alpine:3.24@sha256:<digest>`,
		},
		"image with a short digest": {
			func(wf *wfv1.Workflow) { tmplNamed(wf, "create").Actor.Image = "alpine@sha256:abc" },
			`templates.create.actor.image "alpine@sha256:abc" must be pinned by digest, for example alpine@sha256:<digest>`,
		},
		"automountServiceAccountToken": {
			func(wf *wfv1.Workflow) { tmplNamed(wf, "agent").AutomountServiceAccountToken = new(true) },
			"templates.agent.automountServiceAccountToken: true is not supported for actor templates: no token enters the sandbox",
		},
		"claims": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "create").Actor.Resources.Claims = []apiv1.ResourceClaim{{Name: "c"}}
			},
			"templates.create.actor.resources: only cpu and memory are supported for actor templates, found claims",
		},
		"output artifact": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").Outputs.Artifacts = []wfv1.Artifact{{Name: "report", Path: "/tmp/r", ArtifactLocation: wfv1.ArtifactLocation{GCS: &wfv1.GCSArtifact{Key: "r"}}}}
			},
			"templates.agent.outputs.artifacts.report: gcs artifacts are not implemented yet for actor templates; only s3, and raw for inputs, are supported",
		},
		"input artifact": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").Inputs.Artifacts = []wfv1.Artifact{{Name: "src", Path: "/src", ArtifactLocation: wfv1.ArtifactLocation{Git: &wfv1.GitArtifact{Repo: "https://example.com/r.git"}}}}
			},
			"templates.agent.inputs.artifacts.src: git artifacts are not implemented yet for actor templates; only s3, and raw for inputs, are supported",
		},
		"archiveLocation": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").ArchiveLocation = &wfv1.ArtifactLocation{Azure: &wfv1.AzureArtifact{Blob: "b"}}
			},
			"templates.agent.archiveLocation: azure artifacts are not implemented yet for actor templates; only s3, and raw for inputs, are supported",
		},
		"raw output artifact": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").Outputs.Artifacts = []wfv1.Artifact{{Name: "report", Path: "/tmp/r", ArtifactLocation: wfv1.ArtifactLocation{Raw: &wfv1.RawArtifact{Data: "x"}}}}
			},
			"templates.agent.outputs.artifacts.report: raw artifacts are not implemented yet for actor templates",
		},
		"http input artifact": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").Inputs.Artifacts = []wfv1.Artifact{{Name: "src", Path: "/src", ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: "http://example.com/x"}}}}
			},
			"templates.agent.inputs.artifacts.src: http artifacts are not implemented yet for actor templates",
		},
		"output parameter without path": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").Outputs.Parameters = []wfv1.Parameter{{Name: "p", ValueFrom: &wfv1.ValueFrom{JSONPath: "{.x}"}}}
			},
			"templates.agent.outputs.parameters.p.path must be specified for Actor templates",
		},
	} {
		t.Run(name, func(t *testing.T) {
			wf := actorWorkflow()
			c.mutate(wf)
			assert.ErrorContains(t, validateActor(t, wf, nil, submitOpts()), c.err)
		})
	}
}

// TestActorTemplateAccepted checks shapes that must pass.
func TestActorTemplateAccepted(t *testing.T) {
	for name, mutate := range map[string]func(wf *wfv1.Workflow){
		"create and reuse": func(*wfv1.Workflow) {},
		"one-off actor": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").Actor = &wfv1.ActorTemplate{Image: actorImage, Command: []string{"true"}}
		},
		"one-off fork": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").Actor = &wfv1.ActorTemplate{ForkFrom: "repo", Command: []string{"true"}}
		},
		"keyed fork": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").Actor = &wfv1.ActorTemplate{Key: "copy", ForkFrom: "repo", Command: []string{"true"}}
		},
		"image with tag and digest": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "create").Actor.Image = "alpine:3.24@sha256:ce8e4ef8ed1559d441b027f9361f0c8ebd4152bca5634644a3f628885446b9cd"
		},
		"templated image": func(wf *wfv1.Workflow) {
			wf.Spec.Arguments.Parameters = []wfv1.Parameter{{Name: "image", Value: wfv1.AnyStringPtr("alpine")}}
			tmplNamed(wf, "create").Actor.Image = "{{workflow.parameters.image}}"
		},
		"cpu and memory within the caps": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "create").Actor.Resources = apiv1.ResourceRequirements{
				Limits:   apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("4")},
				Requests: apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("8"), apiv1.ResourceMemory: resource.MustParse("1Gi")},
			}
		},
		"literal env": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").Actor.Env = []apiv1.EnvVar{{Name: "A", Value: "b"}}
		},
		"automountServiceAccountToken false": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").AutomountServiceAccountToken = new(false)
		},
		"honoured template fields": func(wf *wfv1.Workflow) {
			agent := tmplNamed(wf, "agent")
			agent.Timeout = "1h"
			agent.PendingTimeout = "10m"
			agent.RetryStrategy = &wfv1.RetryStrategy{Limit: new(intstr.FromInt32(3)), RetryPolicy: wfv1.RetryPolicyAlways}
			agent.Outputs.Parameters = []wfv1.Parameter{{Name: "p", ValueFrom: &wfv1.ValueFrom{Path: "/tmp/p"}}}
		},
		"s3 artifacts": func(wf *wfv1.Workflow) {
			agent := tmplNamed(wf, "agent")
			agent.Inputs.Artifacts = []wfv1.Artifact{{Name: "in", Path: "/in", ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{Key: "in"}}}}
			agent.Outputs.Artifacts = []wfv1.Artifact{{Name: "out", Path: "/out"}}
			agent.ArchiveLocation = &wfv1.ArtifactLocation{ArchiveLogs: new(false)}
		},
		"reused key no step creates": func(wf *wfv1.Workflow) {
			// The step fails when it starts instead.
			tmplNamed(wf, "agent").Actor.Key = "rpeo"
		},
		"pod-only workflow fields without pod steps": func(wf *wfv1.Workflow) {
			// They apply to argo-agent.
			wf.Spec.NodeSelector = map[string]string{"a": "b"}
			wf.Spec.PodSpecPatch = `{"terminationGracePeriodSeconds": 3}`
		},
		// Main's log is archived through argo-agent, as for a pod step.
		"archiveLogs on an actor template": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").ArchiveLocation = &wfv1.ArtifactLocation{ArchiveLogs: new(true)}
		},
		"archiveLogs on a workflow with actor steps": func(wf *wfv1.Workflow) {
			wf.Spec.ArchiveLogs = new(true)
		},
		"archiveLogs without actor steps": func(wf *wfv1.Workflow) {
			wf.Spec.ArchiveLogs = new(true)
			wf.Spec.Templates = []wfv1.Template{{Name: "main", Container: &apiv1.Container{Image: "alpine"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			wf := actorWorkflow()
			mutate(wf)
			assert.NoError(t, validateActor(t, wf, nil, submitOpts()))
		})
	}
}

// TestActorTemplateDefaults checks that templateDefaults.actor is refused
// from the workflow and its WorkflowTemplate on a workflow with an actor
// template, and that pod-only workflows and workflowDefaults, refused
// at config load instead, are not refused for it.
func TestActorTemplateDefaults(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	defaults := &wfv1.Template{Actor: &wfv1.ActorTemplate{Image: actorImage}}
	const want = "spec.templateDefaults.actor is not supported: set actor fields on each template"
	podWorkflow := func() *wfv1.Workflow {
		return &wfv1.Workflow{Spec: wfv1.WorkflowSpec{Entrypoint: "main", Templates: []wfv1.Template{{Name: "main", Container: &apiv1.Container{Image: "alpine"}}}}}
	}

	t.Run("workflow", func(t *testing.T) {
		wf := actorWorkflow()
		wf.Spec.TemplateDefaults = defaults
		assert.EqualError(t, validateActor(t, wf, nil, Opts{Lint: true}), want)
	})
	t.Run("pod-only workflow", func(t *testing.T) {
		wf := podWorkflow()
		wf.Spec.TemplateDefaults = defaults
		assert.NoError(t, validateActor(t, wf, nil, Opts{Lint: true}))
	})
	t.Run("workflowDefaults", func(t *testing.T) {
		// On a workflow with an actor template, so the check runs.
		wfDefaults := &wfv1.Workflow{Spec: wfv1.WorkflowSpec{TemplateDefaults: defaults}}
		assert.NoError(t, validateActor(t, actorWorkflow(), wfDefaults, Opts{Lint: true}))
	})
	t.Run("WorkflowTemplate", func(t *testing.T) {
		wftmpl := &wfv1.WorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "actor-defaults"}, Spec: actorWorkflow().Spec}
		wftmpl.Spec.TemplateDefaults = defaults
		require.EqualError(t, WorkflowTemplate(ctx, wftmplGetter, cwftmplGetter, wftmpl, nil, Opts{Lint: true}), want)

		// And through a workflowTemplateRef to it.
		require.NoError(t, createWorkflowTemplate(ctx, wftmpl))
		defer func() { _ = deleteWorkflowTemplate(ctx, wftmpl.Name) }()
		wf := &wfv1.Workflow{Spec: wfv1.WorkflowSpec{WorkflowTemplateRef: &wfv1.WorkflowTemplateRef{Name: wftmpl.Name}}}
		assert.EqualError(t, Workflow(ctx, wftmplGetter, cwftmplGetter, wf, nil, Opts{Submit: true}), want)
	})
}

// TestActorGC checks spec.actorGC.strategy: OnWorkflowCompletion and Retain
// are accepted, with or without an actor template; anything else is refused.
func TestActorGC(t *testing.T) {
	podWorkflow := func() *wfv1.Workflow {
		return &wfv1.Workflow{Spec: wfv1.WorkflowSpec{Entrypoint: "main", Templates: []wfv1.Template{{Name: "main", Container: &apiv1.Container{Image: "alpine"}}}}}
	}
	for _, strategy := range []wfv1.ActorGCStrategy{"", wfv1.ActorGCOnWorkflowCompletion, wfv1.ActorGCRetain} {
		t.Run("accepted "+string(strategy), func(t *testing.T) {
			wf := actorWorkflow()
			wf.Spec.ActorGC = &wfv1.ActorGC{Strategy: strategy}
			require.NoError(t, validateActor(t, wf, nil, Opts{Lint: true}))
			pod := podWorkflow()
			pod.Spec.ActorGC = &wfv1.ActorGC{Strategy: strategy}
			require.NoError(t, validateActor(t, pod, nil, Opts{Lint: true}))
		})
	}
	for _, strategy := range []wfv1.ActorGCStrategy{"OnWorkflowSuccess", "OnWorkflowDeletion", "Never", "retain"} {
		t.Run("refused "+string(strategy), func(t *testing.T) {
			wf := actorWorkflow()
			wf.Spec.ActorGC = &wfv1.ActorGC{Strategy: strategy}
			require.EqualError(t, validateActor(t, wf, nil, Opts{Lint: true}), `spec.actorGC.strategy "`+string(strategy)+`" is not supported: use OnWorkflowCompletion or Retain`)
			pod := podWorkflow()
			pod.Spec.ActorGC = &wfv1.ActorGC{Strategy: strategy}
			require.Error(t, validateActor(t, pod, nil, Opts{Lint: true}))
		})
	}
}

// TestActorRuntimeChecks checks the config-dependent checks
// and where they are skipped.
func TestActorRuntimeChecks(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	unconfigured := &ActorRuntimeInfo{}

	for name, opts := range map[string]Opts{
		"lint":       {Lint: true, ActorRuntime: unconfigured},
		"submit":     {Submit: true, ActorRuntime: unconfigured},
		"controller": {ActorRuntime: unconfigured},
	} {
		t.Run("no runtime "+name, func(t *testing.T) {
			assert.ErrorContains(t, validateActor(t, actorWorkflow(), nil, opts), errNoActorRuntime)
		})
	}

	t.Run("CronWorkflow accepted without a runtime", func(t *testing.T) {
		// The cron controller passes no runtime: each scheduled run fails
		// in the workflow controller instead, as no runtime is configured
		// or the namespace is not mapped.
		cronWf := &wfv1.CronWorkflow{
			ObjectMeta: metav1.ObjectMeta{Name: "actor-cron", Namespace: "team-x"},
			Spec:       wfv1.CronWorkflowSpec{Schedules: []string{"* * * * *"}, WorkflowSpec: actorWorkflow().Spec},
		}
		assert.NoError(t, CronWorkflow(ctx, wftmplGetter, cwftmplGetter, cronWf, nil))
	})

	t.Run("actor template not reachable from the entrypoint", func(t *testing.T) {
		wf := actorWorkflow()
		tmplNamed(wf, "main").Steps = nil
		tmplNamed(wf, "main").Container = &apiv1.Container{Image: "alpine"}
		assert.ErrorContains(t, validateActor(t, wf, nil, Opts{ActorRuntime: unconfigured}), errNoActorRuntime)
	})

	t.Run("namespace not mapped", func(t *testing.T) {
		wf := actorWorkflow()
		wf.Namespace = "team-x"
		assert.ErrorContains(t, validateActor(t, wf, nil, submitOpts()), `actor templates are not available in namespace "team-x": it is not mapped to an atespace in actors.substrate.atespaces`)
	})

	t.Run("cpu limit", func(t *testing.T) {
		wf := actorWorkflow()
		tmplNamed(wf, "create").Actor.Resources.Limits = apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("8")}
		assert.ErrorContains(t, validateActor(t, wf, nil, submitOpts()), `templates.create.actor.resources.limits.cpu 8 exceeds the maximum actor size for namespace "team-a" (max cpu: 4)`)
	})

	t.Run("memory request", func(t *testing.T) {
		wf := actorWorkflow()
		tmplNamed(wf, "create").Actor.Resources.Requests = apiv1.ResourceList{apiv1.ResourceMemory: resource.MustParse("16Gi")}
		assert.ErrorContains(t, validateActor(t, wf, nil, submitOpts()), `templates.create.actor.resources.requests.memory 16Gi exceeds the maximum actor size for namespace "team-a" (max memory: 8Gi)`)
	})

	t.Run("no cap", func(t *testing.T) {
		wf := actorWorkflow()
		tmplNamed(wf, "create").Actor.Resources.Limits = apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("64")}
		rt := actorRuntime()
		rt.Namespaces["team-a"] = ActorNamespaceLimits{}
		assert.NoError(t, validateActor(t, wf, nil, Opts{Submit: true, ActorRuntime: rt}))
	})

	t.Run("worker pool", func(t *testing.T) {
		rt := actorRuntime()
		rt.Namespaces["team-a"] = ActorNamespaceLimits{WorkerPools: []string{"large"}}
		opts := Opts{Submit: true, ActorRuntime: rt}

		wf := actorWorkflow()
		wf.Annotations = map[string]string{common.AnnotationKeyActorPool: "large"}
		require.NoError(t, validateActor(t, wf, nil, opts))

		wf.Annotations[common.AnnotationKeyActorPool] = "gpu"
		require.ErrorContains(t, validateActor(t, wf, nil, opts), `worker pool "gpu" (workflows.argoproj.io/actor-pool) is not one that namespace "team-a" may use: it may use large, in actors.substrate.workerPools`)

		// The template's annotation wins over the workflow's.
		for i := range wf.Spec.Templates {
			if wf.Spec.Templates[i].Actor != nil {
				wf.Spec.Templates[i].Annotations = map[string]string{common.AnnotationKeyActorPool: "large"}
			}
		}
		require.NoError(t, validateActor(t, wf, nil, opts))
		tmplNamed(wf, "create").Annotations[common.AnnotationKeyActorPool] = "gpu"
		require.ErrorContains(t, validateActor(t, wf, nil, opts), `templates.create: worker pool "gpu"`)

		// A templated pool is checked when the actor is created.
		wf.Spec.Arguments.Parameters = []wfv1.Parameter{{Name: "pool", Value: wfv1.AnyStringPtr("gpu")}}
		tmplNamed(wf, "create").Annotations[common.AnnotationKeyActorPool] = "{{workflow.parameters.pool}}"
		require.NoError(t, validateActor(t, wf, nil, opts))

		rt.Namespaces["team-a"] = ActorNamespaceLimits{}
		tmplNamed(wf, "create").Annotations[common.AnnotationKeyActorPool] = "large"
		require.ErrorContains(t, validateActor(t, wf, nil, opts), "it may use no named worker pool")
	})

	t.Run("skipped when the runtime is unknown", func(t *testing.T) {
		wf := actorWorkflow()
		wf.Namespace = "team-x"
		tmplNamed(wf, "create").Actor.Resources.Limits = apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("64")}
		assert.NoError(t, validateActor(t, wf, nil, Opts{Lint: true}))
		assert.NoError(t, validateActor(t, wf, nil, Opts{Submit: true}))
	})

	t.Run("namespace checks skipped when the namespace is unknown", func(t *testing.T) {
		wf := actorWorkflow()
		wf.Namespace = ""
		assert.NoError(t, validateActor(t, wf, nil, Opts{Lint: true, ActorRuntime: actorRuntime()}))
	})

	t.Run("skipped for WorkflowTemplates", func(t *testing.T) {
		wftmpl := &wfv1.WorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "actor-tmpl"}, Spec: actorWorkflow().Spec}
		require.NoError(t, WorkflowTemplate(ctx, wftmplGetter, cwftmplGetter, wftmpl, nil, Opts{Lint: true, ActorRuntime: unconfigured}))
		cwftmpl := &wfv1.ClusterWorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "actor-tmpl"}, Spec: actorWorkflow().Spec}
		require.NoError(t, ClusterWorkflowTemplate(ctx, wftmplGetter, cwftmplGetter, cwftmpl, nil, Opts{Lint: true, ActorRuntime: unconfigured}))

		// A workflow submitted from the template is checked.
		require.NoError(t, createWorkflowTemplate(ctx, wftmpl))
		defer func() { _ = deleteWorkflowTemplate(ctx, wftmpl.Name) }()
		wf := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a"}, Spec: wfv1.WorkflowSpec{WorkflowTemplateRef: &wfv1.WorkflowTemplateRef{Name: wftmpl.Name}}}
		require.ErrorContains(t, Workflow(ctx, wftmplGetter, cwftmplGetter, wf, nil, Opts{Submit: true, ActorRuntime: unconfigured}), errNoActorRuntime)
		assert.NoError(t, Workflow(ctx, wftmplGetter, cwftmplGetter, wf, nil, submitOpts()))
	})

	t.Run("static checks run first", func(t *testing.T) {
		wf := actorWorkflow()
		tmplNamed(wf, "create").Actor.Command = nil
		assert.ErrorContains(t, validateActor(t, wf, nil, Opts{ActorRuntime: unconfigured}), "templates.create.actor.command is required")
	})
}
