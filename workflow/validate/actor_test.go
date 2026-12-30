package validate

import (
	"context"
	"fmt"
	"reflect"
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
	"github.com/argoproj/argo-workflows/v4/workflow/fieldtable"
	"github.com/argoproj/argo-workflows/v4/workflow/templateresolution"
)

const actorImage = "my/agent@sha256:0000000000000000000000000000000000000000000000000000000000000000"

const errNoActorRuntime = "actor templates are not available: the workflow controller has no actor runtime (actors.substrate in workflow-controller-configmap)"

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

func submitOpts() Opts {
	return Opts{Submit: true, ActorRuntime: &ActorRuntimeInfo{Configured: true}}
}

// podWorkflow is a workflow without an actor template.
func podWorkflow() *wfv1.Workflow {
	return &wfv1.Workflow{Spec: wfv1.WorkflowSpec{Entrypoint: "main", Templates: []wfv1.Template{{Name: "main", Container: &apiv1.Container{Image: "alpine"}}}}}
}

// actorLimits are the resources of an actor template with the limits cpu and
// memory, each unset if empty.
func actorLimits(cpu, memory string) *wfv1.ActorResourceRequirements {
	r := &wfv1.ActorResourceRequirements{}
	if cpu != "" {
		r.Limits.CPU = new(resource.MustParse(cpu))
	}
	if memory != "" {
		r.Limits.Memory = new(resource.MustParse(memory))
	}
	return r
}

func validateActor(t *testing.T, wf *wfv1.Workflow, wfDefaults *wfv1.Workflow, opts Opts) error {
	t.Helper()
	return Workflow(logging.TestContext(t.Context()), wftmplGetter, cwftmplGetter, wf, wfDefaults, opts)
}

// setNonZero sets v, a settable value, to a value that is set: not zero, and
// not a pointer to zero.
func setNonZero(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		setNonZero(p.Elem())
		v.Set(p)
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
	case reflect.Int, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Struct:
		setNonZero(v.Field(0))
	default:
		panic("setNonZero: unsupported kind " + v.Kind().String())
	}
}

// actorFieldsOf returns the Go names of the Template fields actorTemplateFields
// gives class.
func actorFieldsOf(class actorFieldClass) []string {
	var names []string
	for name, f := range actorTemplateFields {
		if f.class == class {
			names = append(names, name)
		}
	}
	return names
}

// TestActorTemplateFieldsCoverTemplate fails when a Template field has no
// entry in actorTemplateFields, so every new field gets a decision for actor
// templates, and when an entry has no class.
func TestActorTemplateFieldsCoverTemplate(t *testing.T) {
	assert.Empty(t, fieldtable.Problems(reflect.TypeFor[wfv1.Template](), actorTemplateFields, func(typ reflect.Type, sf reflect.StructField, f actorField) string {
		if f.class == 0 {
			return typ.String() + "." + sf.Name + " has no class"
		}
		return ""
	}))
}

// TestActorTemplateUnclassifiedField checks that a Template field without an
// entry in actorTemplateFields is an error, not silently accepted.
func TestActorTemplateUnclassifiedField(t *testing.T) {
	pool := actorTemplateFields["Pool"]
	delete(actorTemplateFields, "Pool")
	defer func() { actorTemplateFields["Pool"] = pool }()
	require.ErrorContains(t, checkActorTemplateFields(&wfv1.Template{Name: "agent"}), "Template.Pool has no actor classification")
}

// TestActorTemplatePodOnlyFields sets each pod-only field on an actor
// template, which refuses it, and sets it empty, which counts as unset.
func TestActorTemplatePodOnlyFields(t *testing.T) {
	names := actorFieldsOf(actorPodOnly)
	require.Len(t, names, 20)
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			wf := actorWorkflow()
			field := reflect.ValueOf(tmplNamed(wf, "agent")).Elem().FieldByName(name)
			setNonZero(field)
			jsonName := fieldtable.JoinPath("", must(reflect.TypeFor[wfv1.Template]().FieldByName(name)))
			assert.ErrorContains(t, validateActor(t, wf, nil, submitOpts()), "templates.agent."+jsonName+" is not supported for actor templates")
		})
	}
	t.Run("retryStrategy.affinity", func(t *testing.T) {
		wf := actorWorkflow()
		tmplNamed(wf, "agent").RetryStrategy = &wfv1.RetryStrategy{Limit: new(intstr.FromInt32(3)), Affinity: &wfv1.RetryAffinity{NodeAntiAffinity: &wfv1.RetryNodeAntiAffinity{}}}
		assert.ErrorContains(t, validateActor(t, wf, nil, submitOpts()), "templates.agent.retryStrategy.affinity is not supported for actor templates")
	})
	t.Run("unset", func(t *testing.T) {
		wf := actorWorkflow()
		agent := tmplNamed(wf, "agent")
		agent.Daemon = new(false)
		agent.Volumes = []apiv1.Volume{}
		agent.NodeSelector = map[string]string{}
		agent.Sidecars = []wfv1.UserContainer{}
		assert.NoError(t, validateActor(t, wf, nil, submitOpts()))
	})
}

func must[T any](v T, ok bool) T {
	if !ok {
		panic("not found")
	}
	return v
}

// TestActorTemplateOtherTypes sets each other template type beside actor.
func TestActorTemplateOtherTypes(t *testing.T) {
	names := actorFieldsOf(actorOtherType)
	require.Len(t, names, 10)
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			wf := actorWorkflow()
			setNonZero(reflect.ValueOf(tmplNamed(wf, "agent")).Elem().FieldByName(name))
			assert.ErrorContains(t, validateActor(t, wf, nil, submitOpts()), "multiple template types specified")
		})
	}
}

// actorCase is a change to actorWorkflow and the error it must cause.
type actorCase struct {
	mutate func(wf *wfv1.Workflow)
	err    string
}

// TestActorStepResult refers to an actor step's outputs.result, which an
// actor step has as a pod step does.
func TestActorStepResult(t *testing.T) {
	wf := actorWorkflow()
	main := tmplNamed(wf, "main")
	main.Outputs.Parameters = []wfv1.Parameter{{Name: "result", ValueFrom: &wfv1.ValueFrom{Parameter: "{{steps.agent.outputs.result}}"}}}
	require.NoError(t, validateActor(t, wf, nil, submitOpts()))
}

// TestActorTemplateChecks has a case per static check.
func TestActorTemplateChecks(t *testing.T) {
	for name, c := range map[string]actorCase{
		"memoize": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").Memoize = &wfv1.Memoize{Key: "k", MaxAge: "1h", Cache: &wfv1.Cache{ConfigMap: &apiv1.LocalObjectReference{Name: "c"}}}
			},
			"templates.agent.memoize is not supported for actor templates",
		},
		"templateDefaults.actor": {
			func(wf *wfv1.Workflow) {
				wf.Spec.TemplateDefaults = &wfv1.Template{Actor: &wfv1.ActorTemplate{Image: actorImage}}
			},
			"spec.templateDefaults.actor is not supported: set actor fields on each template",
		},
		"zero cpu limit": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "create").Actor.Resources = actorLimits("0", "")
			},
			"templates.create.actor.resources.limits.cpu must be more than 0, got 0",
		},
		"negative memory limit": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "create").Actor.Resources = actorLimits("1", "-1Gi")
			},
			"templates.create.actor.resources.limits.memory must be more than 0, got -1Gi",
		},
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
				tmplNamed(wf, "agent").Actor.Resources = actorLimits("1", "")
			},
			"templates.agent.actor.resources can only be set with actor.image: the size is fixed when the actor is created",
		},
		"resources on a fork": {
			func(wf *wfv1.Workflow) {
				a := tmplNamed(wf, "agent").Actor
				a.Key, a.ForkFrom = "", "repo"
				a.Resources = actorLimits("", "1Gi")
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
		"output artifact": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").Outputs.Artifacts = []wfv1.Artifact{{Name: "report", Path: "/tmp/r", ArtifactLocation: wfv1.ArtifactLocation{GCS: &wfv1.GCSArtifact{Key: "r"}}}}
			},
			"templates.agent.outputs.artifacts.report: gcs artifacts are not supported for actor templates; only s3, and raw for inputs, are supported",
		},
		"input artifact": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").Inputs.Artifacts = []wfv1.Artifact{{Name: "src", Path: "/src", ArtifactLocation: wfv1.ArtifactLocation{Git: &wfv1.GitArtifact{Repo: "https://example.com/r.git"}}}}
			},
			"templates.agent.inputs.artifacts.src: git artifacts are not supported for actor templates; only s3, and raw for inputs, are supported",
		},
		"archiveLocation": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").ArchiveLocation = &wfv1.ArtifactLocation{Azure: &wfv1.AzureArtifact{Blob: "b"}}
			},
			"templates.agent.archiveLocation: azure artifacts are not supported for actor templates; only s3, and raw for inputs, are supported",
		},
		"raw output artifact": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").Outputs.Artifacts = []wfv1.Artifact{{Name: "report", Path: "/tmp/r", ArtifactLocation: wfv1.ArtifactLocation{Raw: &wfv1.RawArtifact{Data: "x"}}}}
			},
			"templates.agent.outputs.artifacts.report: raw artifacts are not supported for actor templates",
		},
		"http input artifact": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").Inputs.Artifacts = []wfv1.Artifact{{Name: "src", Path: "/src", ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: "http://example.com/x"}}}}
			},
			"templates.agent.inputs.artifacts.src: http artifacts are not supported for actor templates",
		},
		"pod.name": {
			func(wf *wfv1.Workflow) { tmplNamed(wf, "agent").Actor.Args = []string{"{{pod.name}}"} },
			"templates.agent: failed to resolve {{pod.name}}",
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
		"raw input artifact": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").Inputs.Artifacts = []wfv1.Artifact{{Name: "in", Path: "/in", ArtifactLocation: wfv1.ArtifactLocation{Raw: &wfv1.RawArtifact{Data: "x"}}}}
		},
		"cpu and memory": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "create").Actor.Resources = actorLimits("4", "1Gi")
		},
		"resources without limits": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").Actor.Resources = &wfv1.ActorResourceRequirements{}
		},
		"env": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").Actor.Env = []wfv1.ActorEnvVar{{Name: "A", Value: "b"}}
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
			wf.Spec.NodeSelector = map[string]string{"a": "b"}
			wf.Spec.PodSpecPatch = `{"terminationGracePeriodSeconds": 3}`
			wf.Spec.PodMetadata = &wfv1.Metadata{Labels: map[string]string{"a": "b"}, Annotations: map[string]string{"c": "d"}}
		},
		"archiveLogs on an actor template": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").ArchiveLocation = &wfv1.ArtifactLocation{ArchiveLogs: new(true)}
		},
		"archiveLogs on a workflow with actor steps": func(wf *wfv1.Workflow) {
			wf.Spec.ArchiveLogs = new(true)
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
// template, that pod-only workflows are not refused for it, and that
// validation does not check the workflow defaults for it.
func TestActorTemplateDefaults(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	defaults := &wfv1.Template{Actor: &wfv1.ActorTemplate{Image: actorImage}}
	const want = "spec.templateDefaults.actor is not supported: set actor fields on each template"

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
		// On a workflow with an actor template, where the check runs on the
		// submitted specs only: the workflow defaults are the controller's.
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

// TestActorTemplateDefaultsMemoize checks that templateDefaults.memoize,
// which would be merged into the actor templates, is refused from every spec
// it can come from on a workflow with an actor template, and only there.
func TestActorTemplateDefaultsMemoize(t *testing.T) {
	defaults := &wfv1.Template{Memoize: &wfv1.Memoize{Key: "k", MaxAge: "1h", Cache: &wfv1.Cache{ConfigMap: &apiv1.LocalObjectReference{Name: "c"}}}}
	wfDefaults := &wfv1.Workflow{Spec: wfv1.WorkflowSpec{TemplateDefaults: defaults}}
	const want = "spec.templateDefaults.memoize is not supported for actor templates"

	t.Run("workflow", func(t *testing.T) {
		wf := actorWorkflow()
		wf.Spec.TemplateDefaults = defaults
		assert.ErrorContains(t, validateActor(t, wf, nil, submitOpts()), want)
	})
	t.Run("workflowDefaults", func(t *testing.T) {
		assert.ErrorContains(t, validateActor(t, actorWorkflow(), wfDefaults, submitOpts()), want)
	})
	t.Run("workflowTemplateRef", func(t *testing.T) {
		wftmpl := &wfv1.WorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "actor-memoize"}, Spec: actorWorkflow().Spec}
		wftmpl.Spec.TemplateDefaults = defaults
		require.NoError(t, createWorkflowTemplate(logging.TestContext(t.Context()), wftmpl))
		defer func() { _ = deleteWorkflowTemplate(logging.TestContext(t.Context()), wftmpl.Name) }()
		wf := &wfv1.Workflow{Spec: wfv1.WorkflowSpec{WorkflowTemplateRef: &wfv1.WorkflowTemplateRef{Name: wftmpl.Name}}}
		assert.ErrorContains(t, validateActor(t, wf, nil, submitOpts()), want)
	})
	t.Run("pod-only workflow", func(t *testing.T) {
		wf := podWorkflow()
		wf.Spec.TemplateDefaults = defaults
		assert.NoError(t, validateActor(t, wf, wfDefaults, submitOpts()))
	})
}

// TestActorTemplatesOfHooks checks the actor templates that hooks run
// through a templateRef, which nothing else validates.
func TestActorTemplatesOfHooks(t *testing.T) {
	hooked := wfv1.MustUnmarshalWorkflowTemplate(`
metadata: {name: actor-hooks}
spec:
  templates:
  - name: actor
    actor: {image: "` + actorImage + `", command: ["true"]}
  - name: pod
    container: {image: alpine}
  - name: steps
    steps: [[{name: a, template: pod}], [{name: b, template: actor}]]
  - name: dag
    dag: {tasks: [{name: a, inline: {actor: {image: "` + actorImage + `", command: ["true"]}}}]}
  - name: hooks
    steps: [[{name: a, template: pod, hooks: {running: {expression: "true", template: actor}}}]]
  - name: on-exit
    dag: {tasks: [{name: a, template: pod, onExit: actor}]}
  - name: recursive
    steps: [[{name: a, template: recursive}], [{name: b, template: pod}]]
`)
	require.NoError(t, createWorkflowTemplate(logging.TestContext(t.Context()), hooked))
	defer func() { _ = deleteWorkflowTemplate(logging.TestContext(t.Context()), hooked.Name) }()

	hooks := func(template string) wfv1.LifecycleHooks {
		return wfv1.LifecycleHooks{"running": {Expression: "true", TemplateRef: &wfv1.TemplateRef{Name: hooked.Name, Template: template}}}
	}
	hookable := func() *wfv1.Workflow {
		return wfv1.MustUnmarshalWorkflow(`
spec:
  entrypoint: main
  arguments: {parameters: [{name: t, value: actor}]}
  templates:
  - name: main
    steps: [[{name: s, template: dag}]]
  - name: dag
    dag: {tasks: [{name: t, template: pod}]}
  - name: pod
    container: {image: alpine}
`)
	}
	for where, set := range map[string]func(wf *wfv1.Workflow, h wfv1.LifecycleHooks){
		"workflow": func(wf *wfv1.Workflow, h wfv1.LifecycleHooks) { wf.Spec.Hooks = h },
		"step":     func(wf *wfv1.Workflow, h wfv1.LifecycleHooks) { tmplNamed(wf, "main").Steps[0].Steps[0].Hooks = h },
		"task":     func(wf *wfv1.Workflow, h wfv1.LifecycleHooks) { tmplNamed(wf, "dag").DAG.Tasks[0].Hooks = h },
		"workflowTemplateRef": func(wf *wfv1.Workflow, h wfv1.LifecycleHooks) {
			wftmpl := &wfv1.WorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "with-hooks"}, Spec: *wf.Spec.DeepCopy()}
			wftmpl.Spec.Hooks = h
			_ = deleteWorkflowTemplate(logging.TestContext(t.Context()), wftmpl.Name)
			require.NoError(t, createWorkflowTemplate(logging.TestContext(t.Context()), wftmpl))
			wf.Spec = wfv1.WorkflowSpec{WorkflowTemplateRef: &wfv1.WorkflowTemplateRef{Name: wftmpl.Name}}
		},
	} {
		for template, refused := range map[string]bool{
			"actor": true, "steps": true, "dag": true, "hooks": true, "on-exit": true,
			"pod": false, "recursive": false, "missing": false,
			// Substituted in a template's hooks, but not in the workflow's.
			"{{workflow.parameters.t}}": where == "step" || where == "task",
			"{{= 'actor'}}":             where == "step" || where == "task",
		} {
			t.Run(where+"/"+template, func(t *testing.T) {
				wf := hookable()
				set(wf, hooks(template))
				err := validateActor(t, wf, nil, Opts{ActorRuntime: &ActorRuntimeInfo{}})
				if refused {
					require.ErrorContains(t, err, errNoActorRuntime)
					require.ErrorContains(t, err, "hooks.running")
				} else {
					require.NoError(t, err)
				}
				require.NoError(t, validateActor(t, wf, nil, submitOpts()), "with a runtime")
			})
		}
	}
	_ = deleteWorkflowTemplate(logging.TestContext(t.Context()), "with-hooks")

	t.Run("missing WorkflowTemplate", func(t *testing.T) {
		wf := hookable()
		wf.Spec.Hooks = wfv1.LifecycleHooks{"running": {Expression: "true", TemplateRef: &wfv1.TemplateRef{Name: "missing", Template: "actor"}}}
		require.NoError(t, validateActor(t, wf, nil, Opts{ActorRuntime: &ActorRuntimeInfo{}}))
	})
}

// TestActorTemplatesOfHooksChecked checks that an actor template reached only
// through a hook gets every check of validateActorTemplate, and those of the
// workflow it is in.
func TestActorTemplatesOfHooksChecked(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	hooked := wfv1.MustUnmarshalWorkflowTemplate(`
metadata: {name: actor-hooks-checked}
spec:
  templates:
  - name: actor
    actor: {image: "` + actorImage + `", command: ["true"]}
  - name: unpinned
    actor: {image: alpine, command: ["true"]}
`)
	require.NoError(t, createWorkflowTemplate(ctx, hooked))
	defer func() { _ = deleteWorkflowTemplate(ctx, hooked.Name) }()

	workflow := func(run string) *wfv1.Workflow {
		return wfv1.MustUnmarshalWorkflow(`
spec:
  entrypoint: main
  templates:
  - name: main
    ` + run + `
  - name: pod
    container: {image: alpine}
`)
	}
	for name, run := range map[string]string{
		"step hook": `steps: [[{name: a, template: pod, hooks: {running: {expression: "true", templateRef: {name: actor-hooks-checked, template: %s}}}}]]`,
		"task hook": `dag: {tasks: [{name: a, template: pod, hooks: {running: {expression: "true", templateRef: {name: actor-hooks-checked, template: %s}}}}]}`,
		"step exit": `steps: [[{name: a, template: pod, hooks: {exit: {templateRef: {name: actor-hooks-checked, template: %s}}}}]]`,
		"task exit": `dag: {tasks: [{name: a, template: pod, hooks: {exit: {templateRef: {name: actor-hooks-checked, template: %s}}}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, validateActor(t, workflow(fmt.Sprintf(run, "unpinned")), nil, Opts{Lint: true}), `actor.image "alpine" must be pinned by digest`)
			wf := workflow(fmt.Sprintf(run, "actor"))
			require.NoError(t, validateActor(t, wf, nil, Opts{Lint: true}))
			wf.Spec.TemplateDefaults = &wfv1.Template{Memoize: &wfv1.Memoize{Key: "k"}}
			require.ErrorContains(t, validateActor(t, wf, nil, Opts{Lint: true}), "spec.templateDefaults.memoize is not supported for actor templates")
		})
	}
}

// TestActorTemplatesOfHooksWithOneName checks that a hook's template is checked
// even if another hook ran one with its name, from elsewhere.
func TestActorTemplatesOfHooksWithOneName(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	const pod, actor = `container: {image: alpine}`, `actor: {image: "` + actorImage + `", command: ["true"]}`
	spec := func(run string) string {
		return `
spec:
  templates:
  - name: main
    steps: [[{name: a, template: run}]]
  - name: run
    ` + run
	}
	for _, wftmpl := range []*wfv1.WorkflowTemplate{
		wfv1.MustUnmarshalWorkflowTemplate("metadata: {name: one-name-pod}" + spec(pod)),
		wfv1.MustUnmarshalWorkflowTemplate("metadata: {name: one-name-actor}" + spec(actor)),
	} {
		require.NoError(t, createWorkflowTemplate(ctx, wftmpl))
		t.Cleanup(func() { _ = deleteWorkflowTemplate(ctx, wftmpl.Name) })
	}
	cluster := wfClientset.ArgoprojV1alpha1().ClusterWorkflowTemplates()
	_, err := cluster.Create(ctx, wfv1.MustUnmarshalClusterWorkflowTemplate("metadata: {name: one-name-pod}"+spec(actor)), metav1.CreateOptions{})
	require.NoError(t, err)
	defer func() { _ = cluster.Delete(ctx, "one-name-pod", metav1.DeleteOptions{}) }()

	for name, second := range map[string]string{
		"in another WorkflowTemplate":  `{name: one-name-actor, template: main}`,
		"in a ClusterWorkflowTemplate": `{name: one-name-pod, template: run, clusterScope: true}`,
	} {
		t.Run(name, func(t *testing.T) {
			first := `{name: one-name-pod, template: main}`
			if name == "in a ClusterWorkflowTemplate" {
				first = `{name: one-name-pod, template: run}`
			}
			// Hooks are checked in the order of their names.
			wf := wfv1.MustUnmarshalWorkflow(`
spec:
  entrypoint: main
  hooks: {a: {expression: "true", templateRef: ` + first + `}, b: {expression: "true", templateRef: ` + second + `}}
  templates: [{name: main, container: {image: alpine}}]
`)
			require.ErrorContains(t, validateActor(t, wf, nil, Opts{ActorRuntime: &ActorRuntimeInfo{}}), "hooks.b "+errNoActorRuntime)
		})
	}
}

// TestActorTemplatesOfReferencedHooks checks that a workflow-level hook finds
// its template in the WorkflowTemplate that the workflow runs.
func TestActorTemplatesOfReferencedHooks(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	shared := wfv1.MustUnmarshalWorkflowTemplate(`
metadata: {name: actor-local-hook}
spec:
  entrypoint: pod
  hooks: {running: {expression: "true", template: actor}}
  templates:
  - name: pod
    container: {image: alpine}
  - name: actor
    actor: {image: "` + actorImage + `", command: ["true"]}
`)
	require.NoError(t, createWorkflowTemplate(ctx, shared))
	defer func() { _ = deleteWorkflowTemplate(ctx, shared.Name) }()
	// Validation stores the templates it finds in the workflow, so each call
	// gets a new one.
	wf := func() *wfv1.Workflow {
		return wfv1.MustUnmarshalWorkflow(`spec: {workflowTemplateRef: {name: actor-local-hook}}`)
	}
	require.NoError(t, validateActor(t, wf(), nil, Opts{Lint: true}))
	require.ErrorContains(t, validateActor(t, wf(), nil, Opts{ActorRuntime: &ActorRuntimeInfo{}}), "hooks.running "+errNoActorRuntime)
}

// TestActorTemplatesOfOverriddenHooks checks that only the workflow-level hooks
// that run are checked: the workflow's hook overrides one of the same name from
// its workflowTemplateRef, which overrides one from the workflow defaults.
func TestActorTemplatesOfOverriddenHooks(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	const pod, actor = `{running: {expression: "true", templateRef: {name: hook-templates, template: pod}}}`,
		`{running: {expression: "true", templateRef: {name: hook-templates, template: actor}}}`
	spec := func(hooks string) string {
		return `
spec:
  entrypoint: main
  hooks: ` + hooks + `
  templates: [{name: main, container: {image: alpine}}]
`
	}
	for _, wftmpl := range []*wfv1.WorkflowTemplate{
		wfv1.MustUnmarshalWorkflowTemplate(`
metadata: {name: hook-templates}
spec:
  templates:
  - name: pod
    container: {image: alpine}
  - name: actor
    actor: {image: "` + actorImage + `", command: ["true"]}
`),
		wfv1.MustUnmarshalWorkflowTemplate("metadata: {name: hooked-pod}" + spec(pod)),
		wfv1.MustUnmarshalWorkflowTemplate("metadata: {name: hooked-actor}" + spec(actor)),
	} {
		require.NoError(t, createWorkflowTemplate(ctx, wftmpl))
		t.Cleanup(func() { _ = deleteWorkflowTemplate(ctx, wftmpl.Name) })
	}
	ref := func(name, hooks string) string {
		return `spec: {workflowTemplateRef: {name: ` + name + `}, hooks: ` + hooks + `}`
	}
	defaults := wfv1.MustUnmarshalWorkflow(`spec: {hooks: ` + actor + `}`)

	for name, tc := range map[string]struct {
		wf       string
		defaults *wfv1.Workflow
		refused  bool
	}{
		"workflowTemplateRef":                        {ref("hooked-actor", "{}"), nil, true},
		"workflow over workflowTemplateRef":          {ref("hooked-actor", pod), nil, false},
		"actor over workflowTemplateRef":             {ref("hooked-pod", actor), nil, true},
		"defaults":                                   {spec("{}"), defaults, true},
		"workflow over defaults":                     {spec(pod), defaults, false},
		"workflowTemplateRef over defaults":          {ref("hooked-pod", "{}"), defaults, false},
		"another name than the hook of the defaults": {strings.Replace(spec(pod), "running", "other", 1), defaults, true},
	} {
		t.Run(name, func(t *testing.T) {
			err := validateActor(t, wfv1.MustUnmarshalWorkflow(tc.wf), tc.defaults, Opts{ActorRuntime: &ActorRuntimeInfo{}})
			if tc.refused {
				require.ErrorContains(t, err, "hooks.running "+errNoActorRuntime)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestActorTemplatesOfOnExit checks that the actor template of a step's or DAG
// task's deprecated onExit is checked, in a template of another
// WorkflowTemplate, whose other templates nothing else validates.
func TestActorTemplatesOfOnExit(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	shared := wfv1.MustUnmarshalWorkflowTemplate(`
metadata: {name: actor-on-exit}
spec:
  templates:
  - name: steps
    steps: [[{name: a, template: pod, onExit: actor}]]
  - name: dag
    dag: {tasks: [{name: a, template: pod, onExit: actor}]}
  - name: pod
    container: {image: alpine}
  - name: actor
    actor: {image: "` + actorImage + `", command: ["true"]}
`)
	require.NoError(t, createWorkflowTemplate(ctx, shared))
	defer func() { _ = deleteWorkflowTemplate(ctx, shared.Name) }()
	for _, template := range []string{"steps", "dag"} {
		t.Run(template, func(t *testing.T) {
			wf := wfv1.MustUnmarshalWorkflow(`
spec:
  entrypoint: main
  templates:
  - name: main
    steps: [[{name: s, templateRef: {name: actor-on-exit, template: ` + template + `}}]]
`)
			require.NoError(t, validateActor(t, wf, nil, Opts{Lint: true}))
			err := validateActor(t, wf, nil, Opts{ActorRuntime: &ActorRuntimeInfo{}})
			require.ErrorContains(t, err, "onExit "+errNoActorRuntime)
		})
	}
}

// countingGetter counts the WorkflowTemplates looked up through it.
type countingGetter struct {
	templateresolution.WorkflowTemplateNamespacedGetter
	gets int
}

func (g *countingGetter) Get(ctx context.Context, name string) (*wfv1.WorkflowTemplate, error) {
	g.gets++
	return g.WorkflowTemplateNamespacedGetter.Get(ctx, name)
}

// TestHookTemplateFetchedOnce checks that a template many hooks run is looked
// up once, as every lookup may be an API call.
func TestHookTemplateFetchedOnce(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	shared := wfv1.MustUnmarshalWorkflowTemplate(`
metadata: {name: hooked-pod}
spec: {templates: [{name: pod, container: {image: alpine}}]}
`)
	require.NoError(t, createWorkflowTemplate(ctx, shared))
	defer func() { _ = deleteWorkflowTemplate(ctx, shared.Name) }()
	wf := wfv1.MustUnmarshalWorkflow(`
spec:
  entrypoint: main
  hooks: {running: {expression: "true", templateRef: {name: hooked-pod, template: pod}}, failed: {expression: "true", templateRef: {name: hooked-pod, template: pod}}}
  templates: [{name: main, container: {image: alpine}}]
`)
	getter := &countingGetter{WorkflowTemplateNamespacedGetter: wftmplGetter}
	require.NoError(t, Workflow(ctx, getter, cwftmplGetter, wf, nil, Opts{Lint: true}))
	assert.Equal(t, 1, getter.gets)
}

// TestActorTemplateInline checks inline actor templates whose fields hold a
// variable of the template they are in, which validation has replaced with a
// placeholder by the time it checks them.
func TestActorTemplateInline(t *testing.T) {
	for name, run := range map[string]string{
		"step": `steps: [[{name: a, inline: {actor: {image: "%s", command: ["true"]}}}]]`,
		"task": `dag: {tasks: [{name: a, inline: {actor: {image: "%s", command: ["true"]}}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			workflow := func(image string) *wfv1.Workflow {
				return wfv1.MustUnmarshalWorkflow(`
spec:
  entrypoint: main
  templates:
  - name: main
    steps: [[{name: b, template: run, arguments: {parameters: [{name: image, value: "` + actorImage + `"}]}}]]
  - name: run
    inputs: {parameters: [{name: image}]}
    ` + fmt.Sprintf(run, image))
			}
			require.NoError(t, validateActor(t, workflow("{{inputs.parameters.image}}"), nil, Opts{Lint: true}))
			require.ErrorContains(t, validateActor(t, workflow("alpine"), nil, Opts{Lint: true}), "must be pinned by digest")
		})
	}
}

// TestActorGC checks spec.actorGC.strategy: OnWorkflowCompletion and Retain
// are accepted, with or without an actor template; anything else is refused
// on a workflow with one.
func TestActorGC(t *testing.T) {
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
			require.NoError(t, validateActor(t, pod, nil, Opts{Lint: true}), "it has no effect without an actor template")
			require.NoError(t, validateActor(t, pod, &wfv1.Workflow{Spec: wfv1.WorkflowSpec{ActorGC: pod.Spec.ActorGC}}, Opts{ActorRuntime: &ActorRuntimeInfo{}}), "as the controller validates it, with a bad workflow default merged in")
		})
	}
}

// TestActorRuntimeChecks checks where every actor template is refused, and where
// it isn't.
func TestActorRuntimeChecks(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	for name, opts := range map[string]Opts{
		"submit":     {Submit: true, ActorRuntime: &ActorRuntimeInfo{}},
		"controller": {ActorRuntime: &ActorRuntimeInfo{}},
	} {
		t.Run("no runtime "+name, func(t *testing.T) {
			assert.ErrorContains(t, validateActor(t, actorWorkflow(), nil, opts), errNoActorRuntime)
		})
	}

	t.Run("CronWorkflow", func(t *testing.T) {
		cronWf := &wfv1.CronWorkflow{
			ObjectMeta: metav1.ObjectMeta{Name: "actor-cron", Namespace: "team-x"},
			Spec:       wfv1.CronWorkflowSpec{Schedules: []string{"* * * * *"}, WorkflowSpec: actorWorkflow().Spec},
		}
		require.ErrorContains(t, CronWorkflow(ctx, wftmplGetter, cwftmplGetter, cronWf, nil, Opts{ActorRuntime: &ActorRuntimeInfo{}}), errNoActorRuntime)
		assert.NoError(t, CronWorkflow(ctx, wftmplGetter, cwftmplGetter, cronWf, nil, Opts{}), "the Argo Server doesn't know the runtime")
	})

	t.Run("actor template not reachable from the entrypoint", func(t *testing.T) {
		wf := actorWorkflow()
		tmplNamed(wf, "main").Steps = nil
		tmplNamed(wf, "main").Container = &apiv1.Container{Image: "alpine"}
		assert.ErrorContains(t, validateActor(t, wf, nil, Opts{ActorRuntime: &ActorRuntimeInfo{}}), errNoActorRuntime)
	})

	t.Run("skipped when the runtime is unknown", func(t *testing.T) {
		assert.NoError(t, validateActor(t, actorWorkflow(), nil, Opts{Lint: true}))
		assert.NoError(t, validateActor(t, actorWorkflow(), nil, Opts{Submit: true}))
	})

	t.Run("WorkflowTemplates can be stored", func(t *testing.T) {
		wftmpl := &wfv1.WorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "actor-tmpl"}, Spec: actorWorkflow().Spec}
		require.NoError(t, WorkflowTemplate(ctx, wftmplGetter, cwftmplGetter, wftmpl, nil, Opts{}))
		cwftmpl := &wfv1.ClusterWorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "actor-tmpl"}, Spec: actorWorkflow().Spec}
		require.NoError(t, ClusterWorkflowTemplate(ctx, wftmplGetter, cwftmplGetter, cwftmpl, nil, Opts{}))

		// A workflow submitted from the template is checked.
		require.NoError(t, createWorkflowTemplate(ctx, wftmpl))
		defer func() { _ = deleteWorkflowTemplate(ctx, wftmpl.Name) }()
		wf := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a"}, Spec: wfv1.WorkflowSpec{WorkflowTemplateRef: &wfv1.WorkflowTemplateRef{Name: wftmpl.Name}}}
		require.ErrorContains(t, Workflow(ctx, wftmplGetter, cwftmplGetter, wf, nil, Opts{Submit: true, ActorRuntime: &ActorRuntimeInfo{}}), errNoActorRuntime)
		assert.NoError(t, Workflow(ctx, wftmplGetter, cwftmplGetter, wf, nil, submitOpts()))
	})

	t.Run("size", func(t *testing.T) {
		opts := submitOpts()
		opts.ActorRuntime.MaxSize = config.ActorSize{CPU: new(resource.MustParse("4")), Memory: new(resource.MustParse("8Gi"))}
		wf := actorWorkflow()
		create := tmplNamed(wf, "create").Actor
		create.Resources = actorLimits("4", "8Gi")
		require.NoError(t, validateActor(t, wf, nil, opts), "at the max")

		create.Resources = actorLimits("5", "")
		require.ErrorContains(t, validateActor(t, wf, nil, opts), "templates.create.actor.resources.limits.cpu 5 exceeds the maximum actor size (actors.limits.max.cpu: 4)")

		create.Resources = actorLimits("4", "16Gi")
		require.ErrorContains(t, validateActor(t, wf, nil, opts), "templates.create.actor.resources.limits.memory 16Gi exceeds the maximum actor size (actors.limits.max.memory: 8Gi)")

		require.NoError(t, validateActor(t, wf, nil, submitOpts()), "no max")
		require.NoError(t, validateActor(t, wf, nil, Opts{Submit: true}), "skipped when the runtime is unknown")
	})

	t.Run("static checks run first", func(t *testing.T) {
		wf := actorWorkflow()
		tmplNamed(wf, "create").Actor.Command = nil
		assert.ErrorContains(t, validateActor(t, wf, nil, Opts{ActorRuntime: &ActorRuntimeInfo{}}), "templates.create.actor.command is required")
	})
}

// Two steps of one template that write the actor of the same literal key and
// always both run, with no order between them, are refused: whichever starts
// second would fail. A pair that may work is never refused.
func TestActorUnorderedKeys(t *testing.T) {
	const refusal = `templates.main: "a" and "b" use the same actor.key "repo", and neither runs after the other`
	steps := func(change func(a, b *wfv1.WorkflowStep)) func(*wfv1.Workflow) {
		return func(wf *wfv1.Workflow) {
			group := []wfv1.WorkflowStep{{Name: "a", Template: "agent"}, {Name: "b", Template: "create"}}
			if change != nil {
				change(&group[0], &group[1])
			}
			tmplNamed(wf, "main").Steps[1].Steps = group
		}
	}
	dag := func(tasks ...wfv1.DAGTask) func(*wfv1.Workflow) {
		return func(wf *wfv1.Workflow) {
			main := tmplNamed(wf, "main")
			main.Steps = nil
			main.DAG = &wfv1.DAGTemplate{Tasks: append([]wfv1.DAGTask{{Name: "create", Template: "create"}}, tasks...)}
		}
	}
	for name, tc := range map[string]struct {
		change  func(*wfv1.Workflow)
		refused bool
	}{
		"same step group": {steps(nil), true},
		"dag depends":     {dag(wfv1.DAGTask{Name: "a", Template: "agent", Depends: "create"}, wfv1.DAGTask{Name: "b", Template: "agent", Depends: "create"}), true},
		"dag dependencies": {dag(wfv1.DAGTask{Name: "a", Template: "agent", Dependencies: []string{"create"}},
			wfv1.DAGTask{Name: "b", Template: "agent", Dependencies: []string{"create"}}), true},

		"ordered dag":                  {dag(wfv1.DAGTask{Name: "a", Template: "agent", Depends: "create"}, wfv1.DAGTask{Name: "b", Template: "agent", Depends: "a"}), false},
		"ordered dag, dependent first": {dag(wfv1.DAGTask{Name: "b", Template: "agent", Depends: "a"}, wfv1.DAGTask{Name: "a", Template: "agent", Depends: "create"}), false},
		"ordered through another task": {dag(wfv1.DAGTask{Name: "a", Template: "agent", Depends: "create"},
			wfv1.DAGTask{Name: "other", Template: "other", Depends: "a"}, wfv1.DAGTask{Name: "b", Template: "agent", Depends: "create && other"}), false},
		"depends on either": {dag(wfv1.DAGTask{Name: "a", Template: "agent", Depends: "create || other"}, wfv1.DAGTask{Name: "b", Template: "agent", Depends: "create"},
			wfv1.DAGTask{Name: "other", Template: "other"}), false},
		"depends on a failure": {dag(wfv1.DAGTask{Name: "a", Template: "agent", Depends: "!create"}, wfv1.DAGTask{Name: "b", Template: "agent", Depends: "create"}), false},
		"exclusive depends":    {dag(wfv1.DAGTask{Name: "a", Template: "agent", Depends: "create.Succeeded"}, wfv1.DAGTask{Name: "b", Template: "agent", Depends: "create.Failed"}), false},
		"dag when":             {dag(wfv1.DAGTask{Name: "a", Template: "agent", Depends: "create", When: "false"}, wfv1.DAGTask{Name: "b", Template: "agent", Depends: "create"}), false},
		"dag target": {func(wf *wfv1.Workflow) {
			dag(wfv1.DAGTask{Name: "a", Template: "agent", Depends: "create"}, wfv1.DAGTask{Name: "b", Template: "agent", Depends: "create"})(wf)
			tmplNamed(wf, "main").DAG.Target = "a"
		}, false},
		"dag continueOn": {dag(wfv1.DAGTask{Name: "a", Template: "agent", Dependencies: []string{"create"}, ContinueOn: &wfv1.ContinueOn{Failed: true}},
			wfv1.DAGTask{Name: "b", Template: "agent", Dependencies: []string{"create"}}), false},
		"step when": {steps(func(a, _ *wfv1.WorkflowStep) { a.When = "false" }), false},
		"step loop": {steps(func(a, _ *wfv1.WorkflowStep) { a.WithItems = []wfv1.Item{{Value: []byte(`"x"`)}} }), false},
		"dag loop": {dag(wfv1.DAGTask{Name: "a", Template: "agent", Depends: "create", WithItems: []wfv1.Item{{Value: []byte(`"x"`)}}},
			wfv1.DAGTask{Name: "b", Template: "agent", Depends: "create"}), false},
		"step continueOn": {steps(func(a, _ *wfv1.WorkflowStep) { a.ContinueOn = &wfv1.ContinueOn{Failed: true} }), false},
		"different keys": {func(wf *wfv1.Workflow) {
			steps(nil)(wf)
			tmplNamed(wf, "create").Actor.Key = "other"
		}, false},
		"parameter in the key": {func(wf *wfv1.Workflow) {
			steps(nil)(wf)
			wf.Spec.Arguments.Parameters = []wfv1.Parameter{{Name: "k", Value: wfv1.AnyStringPtr("x")}}
			tmplNamed(wf, "agent").Actor.Key = "{{workflow.parameters.k}}"
			tmplNamed(wf, "create").Actor.Key = "{{workflow.parameters.k}}"
		}, false},
		"readers": {func(wf *wfv1.Workflow) {
			steps(nil)(wf)
			tmplNamed(wf, "main").Steps[1].Steps[1].Template = "agent"
			tmplNamed(wf, "agent").Actor = &wfv1.ActorTemplate{ForkFrom: "repo", Command: []string{"true"}}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			wf := actorWorkflow()
			wf.Spec.Templates = append(wf.Spec.Templates, wfv1.Template{Name: "other", Actor: &wfv1.ActorTemplate{Image: actorImage, Command: []string{"true"}}})
			tc.change(wf)
			err := validateActor(t, wf, nil, submitOpts())
			if tc.refused {
				require.ErrorContains(t, err, refusal)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
