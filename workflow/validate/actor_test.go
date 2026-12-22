package validate

import (
	"reflect"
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
	"github.com/argoproj/argo-workflows/v4/workflow/fieldtable"
)

const actorImage = "my/agent@sha256:0000000000000000000000000000000000000000000000000000000000000000"

const errNoActorRuntime = "actor templates are not available: the workflow controller has no actor runtime"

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

// actorRuntime is a configured runtime.
func actorRuntime() *ActorRuntimeInfo {
	return &ActorRuntimeInfo{Configured: true}
}

func submitOpts() Opts {
	return Opts{Submit: true, ActorRuntime: actorRuntime()}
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
		"env valueFrom": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "agent").Actor.Env = []apiv1.EnvVar{{Name: "TOKEN", ValueFrom: &apiv1.EnvVarSource{SecretKeyRef: &apiv1.SecretKeySelector{Key: "t"}}}}
			},
			"templates.agent.actor.env[0].valueFrom is not supported for actor templates: the sandbox holds no credentials",
		},
		"unsupported resource": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "create").Actor.Resources.Limits = apiv1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
			},
			"templates.create.actor.resources: only cpu and memory are supported for actor templates, found nvidia.com/gpu",
		},
		"templateDefaults.actor": {
			func(wf *wfv1.Workflow) {
				wf.Spec.TemplateDefaults = &wfv1.Template{Actor: &wfv1.ActorTemplate{Image: actorImage}}
			},
			"spec.templateDefaults.actor is not supported: set actor fields on each template",
		},
		"zero cpu limit": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "create").Actor.Resources.Limits = apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("0")}
			},
			"templates.create.actor.resources.limits.cpu must be more than 0, got 0",
		},
		"negative memory request": {
			func(wf *wfv1.Workflow) {
				tmplNamed(wf, "create").Actor.Resources.Requests = apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("1"), apiv1.ResourceMemory: resource.MustParse("-1Gi")}
			},
			"templates.create.actor.resources.requests.memory must be more than 0, got -1Gi",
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
		"node.taskName": func(wf *wfv1.Workflow) {
			tmplNamed(wf, "agent").Actor.Args = []string{"{{node.taskName}}", "{{= node.taskName}}"}
		},
		"cpu and memory": func(wf *wfv1.Workflow) {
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
			wf.Spec.PodMetadata = &wfv1.Metadata{Labels: map[string]string{"a": "b"}, Annotations: map[string]string{"c": "d"}}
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
// template, that pod-only workflows are not refused for it, and that
// validation does not check the workflow defaults for it.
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

// TestCheckDAGActorKeysUnsorted checks tasks listed before the ones they
// depend on, which validateDAG sorts first.
func TestCheckDAGActorKeysUnsorted(t *testing.T) {
	keyed := &wfv1.Template{Actor: &wfv1.ActorTemplate{Key: "repo", Image: actorImage}}
	tmpl := &wfv1.Template{Name: "main", DAG: &wfv1.DAGTemplate{Tasks: []wfv1.DAGTask{{Name: "last", Depends: "middle"}, {Name: "middle", Depends: "first"}, {Name: "first"}}}}
	dctx := &dagValidationContext{tasks: map[string]wfv1.DAGTask{}, dependencies: map[string]map[string]common.DependencyType{}}
	resolved := map[string]*wfv1.Template{}
	for _, task := range tmpl.DAG.Tasks {
		dctx.tasks[task.Name] = task
		resolved[task.Name] = keyed
	}
	require.NoError(t, checkDAGActorKeys(logging.TestContext(t.Context()), tmpl, dctx, resolved))
}

// TestActorTemplateDefaultsMemoize checks that templateDefaults.memoize,
// which would be merged into the actor templates, is refused from every spec
// it can come from on a workflow with an actor template, and only there.
func TestActorTemplateDefaultsMemoize(t *testing.T) {
	defaults := &wfv1.Template{Memoize: &wfv1.Memoize{Key: "k", MaxAge: "1h", Cache: &wfv1.Cache{ConfigMap: &apiv1.LocalObjectReference{Name: "c"}}}}
	wfDefaults := &wfv1.Workflow{Spec: wfv1.WorkflowSpec{TemplateDefaults: defaults}}
	const want = "spec.templateDefaults.memoize is not supported for actor templates"
	podWorkflow := func() *wfv1.Workflow {
		return &wfv1.Workflow{Spec: wfv1.WorkflowSpec{Entrypoint: "main", Templates: []wfv1.Template{{Name: "main", Container: &apiv1.Container{Image: "alpine"}}}}}
	}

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
	podWorkflow := func() *wfv1.Workflow {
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
				wf := podWorkflow()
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
		wf := podWorkflow()
		wf.Spec.Hooks = wfv1.LifecycleHooks{"running": {Expression: "true", TemplateRef: &wfv1.TemplateRef{Name: "missing", Template: "actor"}}}
		require.NoError(t, validateActor(t, wf, nil, Opts{ActorRuntime: &ActorRuntimeInfo{}}))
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

	t.Run("CronWorkflow", func(t *testing.T) {
		cronWf := &wfv1.CronWorkflow{
			ObjectMeta: metav1.ObjectMeta{Name: "actor-cron", Namespace: "team-x"},
			Spec:       wfv1.CronWorkflowSpec{Schedules: []string{"* * * * *"}, WorkflowSpec: actorWorkflow().Spec},
		}
		require.ErrorContains(t, CronWorkflow(ctx, wftmplGetter, cwftmplGetter, cronWf, nil, Opts{ActorRuntime: unconfigured}), errNoActorRuntime)
		assert.NoError(t, CronWorkflow(ctx, wftmplGetter, cwftmplGetter, cronWf, nil, Opts{}), "the Argo Server doesn't know the runtime")
	})

	t.Run("actor template not reachable from the entrypoint", func(t *testing.T) {
		wf := actorWorkflow()
		tmplNamed(wf, "main").Steps = nil
		tmplNamed(wf, "main").Container = &apiv1.Container{Image: "alpine"}
		assert.ErrorContains(t, validateActor(t, wf, nil, Opts{ActorRuntime: unconfigured}), errNoActorRuntime)
	})

	t.Run("skipped when the runtime is unknown", func(t *testing.T) {
		assert.NoError(t, validateActor(t, actorWorkflow(), nil, Opts{Lint: true}))
		assert.NoError(t, validateActor(t, actorWorkflow(), nil, Opts{Submit: true}))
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

	t.Run("size", func(t *testing.T) {
		rt := actorRuntime()
		rt.MaxSize = config.ActorSize{CPU: new(resource.MustParse("4")), Memory: new(resource.MustParse("8Gi"))}
		opts := Opts{Submit: true, ActorRuntime: rt}
		wf := actorWorkflow()
		create := tmplNamed(wf, "create")
		create.Actor.Resources.Limits = apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("4")}
		create.Actor.Resources.Requests = apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("8"), apiv1.ResourceMemory: resource.MustParse("8Gi")}
		require.NoError(t, validateActor(t, wf, nil, opts), "at the max, and a request over it under a limit within it")

		create.Actor.Resources.Limits[apiv1.ResourceCPU] = resource.MustParse("5")
		require.ErrorContains(t, validateActor(t, wf, nil, opts), "templates.create.actor.resources.limits.cpu 5 exceeds the maximum actor size (actors.limits.max.cpu: 4)")

		create.Actor.Resources.Limits[apiv1.ResourceCPU] = resource.MustParse("4")
		create.Actor.Resources.Requests[apiv1.ResourceMemory] = resource.MustParse("16Gi")
		require.ErrorContains(t, validateActor(t, wf, nil, opts), "templates.create.actor.resources.requests.memory 16Gi exceeds the maximum actor size (actors.limits.max.memory: 8Gi)")

		require.NoError(t, validateActor(t, wf, nil, submitOpts()), "no max")
		require.NoError(t, validateActor(t, wf, nil, Opts{Submit: true}), "skipped when the runtime is unknown")
	})

	t.Run("static checks run first", func(t *testing.T) {
		wf := actorWorkflow()
		tmplNamed(wf, "create").Actor.Command = nil
		assert.ErrorContains(t, validateActor(t, wf, nil, Opts{ActorRuntime: unconfigured}), "templates.create.actor.command is required")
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

		"ordered dag": {dag(wfv1.DAGTask{Name: "a", Template: "agent", Depends: "create"}, wfv1.DAGTask{Name: "b", Template: "agent", Depends: "a"}), false},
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
