package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestWorkflowTemplateRef(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()), wfv1.MustUnmarshalWorkflow(wfWithTmplRef), wfv1.MustUnmarshalWorkflowTemplate(wfTmpl))
	defer cancel()

	ctx := logging.TestContext(t.Context())
	woc := newWorkflowOperationCtx(ctx, wfv1.MustUnmarshalWorkflow(wfWithTmplRef), controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.MustUnmarshalWorkflowTemplate(wfTmpl).Spec.Templates, woc.execWf.Spec.Templates)
	assert.Equal(t, woc.wf.Spec.Entrypoint, woc.execWf.Spec.Entrypoint)
	// verify we copy these values
	assert.Len(t, woc.volumes, 1, "volumes from workflow template")
	// and these
	assert.Equal(t, "my-sa", woc.globalParams["workflow.serviceAccountName"])
	assert.Equal(t, "77", woc.globalParams["workflow.priority"])
}

func TestWorkflowTemplateRefWithArgs(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(wfWithTmplRef)
	wftmpl := wfv1.MustUnmarshalWorkflowTemplate(wfTmpl)

	ctx := logging.TestContext(t.Context())
	t.Run("CheckArgumentPassing", func(t *testing.T) {
		args := []wfv1.Parameter{
			{
				Name:  "param1",
				Value: wfv1.AnyStringPtr("test"),
			},
		}
		wf.Spec.Arguments.Parameters = util.MergeParameters(wf.Spec.Arguments.Parameters, args)
		cancel, controller := newController(ctx, wf, wftmpl)
		defer cancel()
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Equal(t, "test", woc.globalParams["workflow.parameters.param1"])
	})
}

func TestWorkflowTemplateRefWithWorkflowTemplateArgs(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(wfWithTmplRef)
	wftmpl := wfv1.MustUnmarshalWorkflowTemplate(wfTmpl)

	ctx := logging.TestContext(t.Context())
	t.Run("CheckArgumentFromWFT", func(t *testing.T) {
		args := []wfv1.Parameter{
			{
				Name:  "param1",
				Value: wfv1.AnyStringPtr("test"),
			},
		}
		wftmpl.Spec.Arguments.Parameters = util.MergeParameters(wf.Spec.Arguments.Parameters, args)
		cancel, controller := newController(ctx, wf, wftmpl)
		defer cancel()
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Equal(t, "test", woc.globalParams["workflow.parameters.param1"])
	})

	t.Run("CheckMergingWFDefaults", func(t *testing.T) {
		wfDefaultActiveS := int64(5)
		cancel, controller := newController(ctx, wf, wftmpl)
		defer cancel()
		controller.Config.WorkflowDefaults = &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{
				ActiveDeadlineSeconds: &wfDefaultActiveS,
			},
		}
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Equal(t, wfDefaultActiveS, *woc.execWf.Spec.ActiveDeadlineSeconds)
	})
	t.Run("CheckMergingWFTandWF", func(t *testing.T) {
		wfActiveS := int64(10)
		wftActiveS := int64(10)
		wfDefaultActiveS := int64(5)

		wftmpl.Spec.ActiveDeadlineSeconds = &wftActiveS
		cancel, controller := newController(ctx, wf, wftmpl)
		defer cancel()
		controller.Config.WorkflowDefaults = &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{
				ActiveDeadlineSeconds: &wfDefaultActiveS,
			},
		}
		wf.Spec.ActiveDeadlineSeconds = &wfActiveS
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Equal(t, wfActiveS, *woc.execWf.Spec.ActiveDeadlineSeconds)

		wf.Spec.ActiveDeadlineSeconds = nil
		woc = newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Equal(t, wftActiveS, *woc.execWf.Spec.ActiveDeadlineSeconds)
	})
}

const invalidWF = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: ui-workflow-error
  namespace: argo
spec:
  entrypoint: main
  workflowTemplateRef:
    name: not-exists
`

func TestWorkflowTemplateRefInvalidWF(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(invalidWF)
	t.Run("ProcessWFWithStoredWFT", func(t *testing.T) {
		cancel, controller := newController(logging.TestContext(t.Context()), wf)
		defer cancel()
		ctx := logging.TestContext(t.Context())
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Equal(t, wfv1.WorkflowError, woc.wf.Status.Phase)
	})
}

var wftWithParam = `
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: params-test-1
  namespace: default
spec:
  entrypoint: main
  arguments:
    parameters:
      - name: a-a
        value: "10"
      - name: b
        value: ""
      - name: c-c
        value: "0"
      - name: d
        value: ""
      - name: e-e
        value: "10"
      - name: f
        value: ""
      - name: g-g
        value: "1"
      - name: h
        value: ""
      - name: i-i
        value: "{}"
      - name: things
        value: "[]"

  templates:
    - name: main
      steps:
        - - name: echoitems
            template: echo

    - name: echo
      container:
        image: busybox
        command: [echo]
        args: ["{{workflows.parameters.a-a}} = {{workflows.parameters.g-g}}"]
`

var wfWithParam = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: params-test-1-grx2n
  namespace: default
spec:
  arguments:
    parameters:
    - name: f
      value: f
    - name: g-g
      value: 2
    - name: h
      value: h
    - name: i-i
      value: '{}'
    - name: things
      value: '[{"a":"1","nested":{"B":"3"}},{"a":"2"}]'
    - name: a-a
      value: 5
  workflowTemplateRef:
    name: params-test-1
`

func TestWorkflowTemplateRefParamMerge(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(wfWithParam)
	wftmpl := wfv1.MustUnmarshalWorkflowTemplate(wftWithParam)

	t.Run("CheckArgumentFromWF", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, wf, wftmpl)
		defer cancel()
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Equal(t, wf.Spec.Arguments.Parameters, woc.wf.Spec.Arguments.Parameters)
	})
}

var wftWithValueFromParam = `
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: wf-template-echo
  namespace: argo
spec:
  entrypoint: echo
  arguments:
    parameters:
      - name: message
        valueFrom:
          configMapKeyRef:
            name: config-properties
            key: message
  templates:
    - name: echo
      container:
        image: busybox
        command: [echo]
        args: ["{{workflow.parameters.message}}"]
`

var wfWithValueParamOverride = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: wf-parameter-overwrite-
  namespace: argo
spec:
  entrypoint: echo
  arguments:
    parameters:
      - name: message
        value: "configmap argument overwrite with argument"
  workflowTemplateRef:
    name: wf-template-echo
`

// https://github.com/argoproj/argo-workflows/issues/14426
func TestWorkflowTemplateRefValueFromParamOverwrite(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(wfWithValueParamOverride)
	wftmpl := wfv1.MustUnmarshalWorkflowTemplate(wftWithValueFromParam)
	t.Run("CheckArgumentFromWFT", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, wf, wftmpl)
		defer cancel()
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Equal(t, wf.Spec.Arguments.Parameters, woc.execWf.Spec.Arguments.Parameters)
		assert.Equal(t, "configmap argument overwrite with argument", woc.execWf.Spec.Arguments.Parameters[0].Value.String())
	})
}

var wftWithValueParameter = `
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: wf-template-echo
  namespace: default
spec:
  entrypoint: echo
  arguments:
    parameters:
      - name: message
        value: "message from workflow template"
  templates:
    - name: echo
      container:
        image: busybox
        command: [echo]
        args: ["{{workflow.parameters.message}}"]
`

var wfWithValueFromParamOverride = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: wf-parameter-overwrite-
  namespace: default
spec:
  entrypoint: echo
  arguments:
    parameters:
      - name: message
        valueFrom:
          configMapKeyRef:
            name: config-properties
            key: message
  workflowTemplateRef:
    name: wf-template-echo
`

var configMapMessage = `
apiVersion: v1
kind: ConfigMap
metadata:
  name: config-properties
  namespace: default
  labels:
    workflows.argoproj.io/configmap-type: Parameter
data:
  message: "message from configmap"
`

func TestWorkflowTemplateRefValueParamOverwrite(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(wfWithValueFromParamOverride)
	wftmpl := wfv1.MustUnmarshalWorkflowTemplate(wftWithValueParameter)
	t.Run("CheckArgumentFromWFT", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, wf, wftmpl)
		defer cancel()
		var cm apiv1.ConfigMap
		wfv1.MustUnmarshal([]byte(configMapMessage), &cm)
		_, err := controller.kubeclientset.CoreV1().ConfigMaps(cm.Namespace).Create(ctx, &cm, metav1.CreateOptions{})
		require.NoError(t, err)
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Equal(t, wf.Spec.Arguments.Parameters, woc.execWf.Spec.Arguments.Parameters)
		assert.Equal(t, "config-properties", woc.execWf.Spec.Arguments.Parameters[0].ValueFrom.ConfigMapKeyRef.Name)
		assert.Equal(t, "message", woc.execWf.Spec.Arguments.Parameters[0].ValueFrom.ConfigMapKeyRef.Key)
	})
}

var wftWithArtifact = `
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: artifact-test-1
  namespace: test-namespace
spec:
  entrypoint: main
  arguments:
    artifacts:
    - name: binary-file
      http:
        url: https://a.server.io/file
    - name: data-file
      http:
        url: https://b.server.io/data

  templates:
    - name: main
      steps:
        - - name: process-data
            template: process

    - name: process
      inputs:
        artifacts:
          - name: binary-file
            path: /usr/local/bin/binfile
            mode: 0755
          - name: data-file
            path: /tmp/data
            mode: 0755
      container:
        image: busybox
        command: [sh, -c]
        args: ["binary-file /tmp/data"]
`

const wfWithTemplateWithArtifact = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: workflow-from-artifact-test-1-
  namespace: test-namespace
spec:
  arguments:
    artifacts:
    - name: own-file
      http:
        url: https://local/blob
  workflowTemplateRef:
    name: artifact-test-1
`

// Under Strict or Secure a submitter must not read a ConfigMap the
// WorkflowTemplate does not give the parameter.
func TestWorkflowTemplateRefConfigMapParamUnderStrict(t *testing.T) {
	for _, mode := range []config.TemplateReferencing{config.TemplateReferencingStrict, config.TemplateReferencingSecure} {
		t.Run(string(mode), func(t *testing.T) { testWorkflowTemplateRefConfigMapParam(t, mode) })
	}
}

func testWorkflowTemplateRefConfigMapParam(t *testing.T, mode config.TemplateReferencing) {
	var cm apiv1.ConfigMap
	wfv1.MustUnmarshal("@testdata/operator_workflow_template_ref/config-map-message.yaml", &cm)
	run := func(t *testing.T, wf *wfv1.Workflow, wftmpl *wfv1.WorkflowTemplate, setup ...func(*WorkflowController)) *wfOperationCtx {
		t.Helper()
		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, wf, wftmpl)
		t.Cleanup(cancel)
		require.NoError(t, controller.typedConfigMapInformer.GetIndexer().Add(cm.DeepCopy()))
		controller.Config.WorkflowRestrictions = &config.WorkflowRestrictions{TemplateReferencing: mode}
		for _, f := range setup {
			f(controller)
		}
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		return woc
	}
	cmTmpl := func() *wfv1.WorkflowTemplate {
		wftmpl := wfv1.MustUnmarshalWorkflowTemplate("@testdata/operator_workflow_template_ref/wft-with-value-from-param.yaml")
		wftmpl.Namespace = cm.Namespace
		return wftmpl
	}
	valueWf := func() *wfv1.Workflow {
		wf := wfv1.MustUnmarshalWorkflow("@testdata/operator_workflow_template_ref/wf-with-value-param-override.yaml")
		wf.Namespace = cm.Namespace
		return wf
	}

	t.Run("rejects submitter configMapKeyRef", func(t *testing.T) {
		woc := run(t, wfv1.MustUnmarshalWorkflow("@testdata/operator_workflow_template_ref/wf-with-value-from-param-override.yaml"),
			wfv1.MustUnmarshalWorkflowTemplate("@testdata/operator_workflow_template_ref/wft-with-value-parameter.yaml"))
		assert.Equal(t, wfv1.WorkflowError, woc.wf.Status.Phase)
		assert.Contains(t, woc.wf.Status.Message, "arguments.parameters [message]")
		assert.Nil(t, woc.wf.Status.StoredWorkflowSpec)
	})

	t.Run("allows template configMapKeyRef", func(t *testing.T) {
		wf := valueWf()
		wf.Spec.Arguments = wfv1.Arguments{}
		woc := run(t, wf, cmTmpl())
		assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
		assert.Equal(t, "message from configmap", woc.globalParams["workflow.parameters.message"])
	})

	t.Run("allows value override of template configMapKeyRef", func(t *testing.T) {
		woc := run(t, valueWf(), cmTmpl())
		assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
		assert.Equal(t, "configmap argument overwrite with argument", woc.globalParams["workflow.parameters.message"])
	})

	t.Run("allows restating a defaults configMapKeyRef", func(t *testing.T) {
		wf := valueWf()
		wf.Spec.Arguments = wfv1.Arguments{Parameters: []wfv1.Parameter{{
			Name: "fromdefault",
			ValueFrom: &wfv1.ValueFrom{ConfigMapKeyRef: &apiv1.ConfigMapKeySelector{
				LocalObjectReference: apiv1.LocalObjectReference{Name: cm.Name}, Key: "message",
			}},
		}}}
		woc := run(t, wf, cmTmpl(), func(controller *WorkflowController) {
			controller.Config.WorkflowDefaults = &wfv1.Workflow{Spec: wfv1.WorkflowSpec{Arguments: wfv1.Arguments{Parameters: []wfv1.Parameter{{
				Name: "fromdefault",
				ValueFrom: &wfv1.ValueFrom{ConfigMapKeyRef: &apiv1.ConfigMapKeySelector{
					LocalObjectReference: apiv1.LocalObjectReference{Name: cm.Name}, Key: "message",
				}},
			}}}}}
		})
		assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, woc.wf.Status.Message)
		assert.Equal(t, "message from configmap", woc.globalParams["workflow.parameters.fromdefault"])
	})

	// A later merge, after a suspend change, uses the stored spec as the baseline.
	t.Run("rejects adding configMapKeyRef when suspending a running Workflow", func(t *testing.T) {
		wf := valueWf()
		wf.Spec.Arguments = wfv1.Arguments{}
		woc := run(t, wf, cmTmpl())
		require.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
		wf1 := woc.wf.DeepCopy()
		wf1.Spec.Suspend = new(true)
		wf1.Spec.Arguments = wfv1.Arguments{Parameters: []wfv1.Parameter{{
			Name: "other",
			ValueFrom: &wfv1.ValueFrom{ConfigMapKeyRef: &apiv1.ConfigMapKeySelector{
				LocalObjectReference: apiv1.LocalObjectReference{Name: cm.Name}, Key: "message",
			}},
		}}}
		ctx := logging.TestContext(t.Context())
		woc1 := newWorkflowOperationCtx(ctx, wf1, woc.controller)
		woc1.operate(ctx)
		assert.Equal(t, wfv1.WorkflowError, woc1.wf.Status.Phase)
		assert.Contains(t, woc1.wf.Status.Message, "arguments.parameters [other]")
	})

	t.Run("keeps template configMapKeyRef across suspend and resume", func(t *testing.T) {
		wf := valueWf()
		wf.Spec.Arguments = wfv1.Arguments{}
		woc := run(t, wf, cmTmpl())
		require.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
		ctx := logging.TestContext(t.Context())
		wf1 := woc.wf.DeepCopy()
		wf1.Spec.Suspend = new(true)
		woc1 := newWorkflowOperationCtx(ctx, wf1, woc.controller)
		woc1.operate(ctx)
		require.NotEqual(t, wfv1.WorkflowError, woc1.wf.Status.Phase, woc1.wf.Status.Message)
		require.True(t, *woc1.wf.Status.StoredWorkflowSpec.Suspend)
		wf2 := woc1.wf.DeepCopy()
		wf2.Spec.Suspend = nil
		woc2 := newWorkflowOperationCtx(ctx, wf2, woc.controller)
		woc2.operate(ctx)
		// On this branch the fake pod from the first run has no phase, so the second run may fail on
		// that; what matters here is that the parameter check did not reject the resumed workflow.
		assert.NotContains(t, woc2.wf.Status.Message, "arguments.parameters")
		assert.Nil(t, woc2.wf.Status.StoredWorkflowSpec.Suspend)
		ref := woc2.wf.Status.StoredWorkflowSpec.Arguments.Parameters[0].ValueFrom.ConfigMapKeyRef
		assert.Equal(t, "config-properties", ref.Name)
		assert.Equal(t, "message", ref.Key)
	})
}

func TestWorkflowTemplateRefGetArtifactsFromTemplate(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(wfWithTemplateWithArtifact)
	wftmpl := wfv1.MustUnmarshalWorkflowTemplate(wftWithArtifact)

	t.Run("CheckArtifactArgumentFromWF", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, wf, wftmpl)
		defer cancel()
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Len(t, woc.execWf.Spec.Arguments.Artifacts, 3)

		assert.Equal(t, "own-file", woc.execWf.Spec.Arguments.Artifacts[0].Name)
		assert.Equal(t, "binary-file", woc.execWf.Spec.Arguments.Artifacts[1].Name)
		assert.Equal(t, "data-file", woc.execWf.Spec.Arguments.Artifacts[2].Name)
	})
}

func TestWorkflowTemplateRefWithShutdownAndSuspend(t *testing.T) {
	t.Run("EntryPointMissingInStoredWfSpec", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(wfWithTmplRef)
		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, wf, wfv1.MustUnmarshalWorkflowTemplate(wfTmpl))
		defer cancel()
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Nil(t, woc.wf.Status.StoredWorkflowSpec.Suspend)
		wf1 := woc.wf.DeepCopy()
		// Updating Pod state
		makePodsPhase(ctx, woc, apiv1.PodPending)
		wf1.Status.StoredWorkflowSpec.Entrypoint = ""
		woc1 := newWorkflowOperationCtx(ctx, wf1, controller)
		woc1.operate(ctx)
		assert.NotNil(t, woc1.wf.Status.StoredWorkflowSpec.Entrypoint)
		assert.Equal(t, woc.wf.Spec.Entrypoint, woc1.wf.Status.StoredWorkflowSpec.Entrypoint)
	})

	t.Run("WorkflowTemplateRefWithSuspend", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(wfWithTmplRef)
		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, wf, wfv1.MustUnmarshalWorkflowTemplate(wfTmpl))
		defer cancel()
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Nil(t, woc.wf.Status.StoredWorkflowSpec.Suspend)
		wf1 := woc.wf.DeepCopy()
		// Updating Pod state
		makePodsPhase(ctx, woc, apiv1.PodPending)
		wf1.Spec.Suspend = ptr.To(true)
		woc1 := newWorkflowOperationCtx(ctx, wf1, controller)
		woc1.operate(ctx)
		assert.NotNil(t, woc1.wf.Status.StoredWorkflowSpec.Suspend)
		assert.True(t, *woc1.wf.Status.StoredWorkflowSpec.Suspend)
	})
	t.Run("WorkflowTemplateRefWithShutdownTerminate", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(wfWithTmplRef)
		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, wf, wfv1.MustUnmarshalWorkflowTemplate(wfTmpl))
		defer cancel()
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Empty(t, woc.wf.Status.StoredWorkflowSpec.Shutdown)
		wf1 := woc.wf.DeepCopy()
		// Updating Pod state
		makePodsPhase(ctx, woc, apiv1.PodPending)
		wf1.Spec.Shutdown = wfv1.ShutdownStrategyTerminate
		woc1 := newWorkflowOperationCtx(ctx, wf1, controller)
		woc1.operate(ctx)
		assert.NotEmpty(t, woc1.wf.Status.StoredWorkflowSpec.Shutdown)
		assert.Equal(t, wfv1.ShutdownStrategyTerminate, woc1.wf.Status.StoredWorkflowSpec.Shutdown)
		for _, node := range woc1.wf.Status.Nodes {
			require.NotNil(t, node)
			assert.Contains(t, node.Message, "workflow shutdown with strategy")
			assert.Contains(t, node.Message, "Terminate")
		}
	})
	t.Run("WorkflowTemplateRefWithShutdownStop", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(wfWithTmplRef)
		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, wf, wfv1.MustUnmarshalWorkflowTemplate(wfTmpl))
		defer cancel()
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		assert.Empty(t, woc.wf.Status.StoredWorkflowSpec.Shutdown)
		wf1 := woc.wf.DeepCopy()
		// Updating Pod state
		makePodsPhase(ctx, woc, apiv1.PodPending)
		wf1.Spec.Shutdown = wfv1.ShutdownStrategyStop
		woc1 := newWorkflowOperationCtx(ctx, wf1, controller)
		woc1.operate(ctx)
		assert.NotEmpty(t, woc1.wf.Status.StoredWorkflowSpec.Shutdown)
		assert.Equal(t, wfv1.ShutdownStrategyStop, woc1.wf.Status.StoredWorkflowSpec.Shutdown)
		for _, node := range woc1.wf.Status.Nodes {
			require.NotNil(t, node)
			assert.Contains(t, node.Message, "workflow shutdown with strategy")
			assert.Contains(t, node.Message, "Stop")
		}
	})
	t.Run("WorkflowTemplateRefWithSuspendWithShutdownTerminate", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(wfWithTmplRef)
		wf1 := wf.DeepCopy()
		wf1.Spec.Suspend = ptr.To(true)
		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, wf1, wfv1.MustUnmarshalWorkflowTemplate(wfTmpl))
		defer cancel()

		woc := newWorkflowOperationCtx(ctx, wf1, controller)
		woc.operate(ctx)
		assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
		assert.Empty(t, woc.wf.Status.Nodes)
		require.NotNil(t, woc.wf.Status.StoredWorkflowSpec.Suspend)
		assert.True(t, *woc.wf.Status.StoredWorkflowSpec.Suspend)

		wf2 := woc.wf.DeepCopy()
		wf2.Spec.Shutdown = wfv1.ShutdownStrategyTerminate
		woc = newWorkflowOperationCtx(ctx, wf2, controller)
		woc.operate(ctx)

		node := woc.wf.Status.Nodes.FindByDisplayName(wf.Name)
		require.NotNil(t, node)
		assert.Equal(t, wfv1.NodeFailed, node.Phase)
		assert.Contains(t, node.Message, "workflow shutdown with strategy")
		assert.Contains(t, node.Message, "Terminate")

		assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
		assert.Equal(t, "Stopped with strategy 'Terminate'", woc.wf.Status.Message)
	})

	t.Run("WorkflowTemplateRefWithSuspendWithShutdownStop", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(wfWithTmplRef)
		wf1 := wf.DeepCopy()
		wf1.Spec.Suspend = ptr.To(true)
		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, wf1, wfv1.MustUnmarshalWorkflowTemplate(wfTmpl))
		defer cancel()

		woc := newWorkflowOperationCtx(ctx, wf1, controller)
		woc.operate(ctx)
		assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
		assert.Empty(t, woc.wf.Status.Nodes)
		require.NotNil(t, woc.wf.Status.StoredWorkflowSpec.Suspend)
		assert.True(t, *woc.wf.Status.StoredWorkflowSpec.Suspend)

		wf2 := woc.wf.DeepCopy()
		wf2.Spec.Shutdown = wfv1.ShutdownStrategyStop
		woc = newWorkflowOperationCtx(ctx, wf2, controller)
		woc.operate(ctx)

		node := woc.wf.Status.Nodes.FindByDisplayName(wf.Name)
		require.NotNil(t, node)
		assert.Equal(t, wfv1.NodeFailed, node.Phase)
		assert.Contains(t, node.Message, "workflow shutdown with strategy")
		assert.Contains(t, node.Message, "Stop")

		assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
		assert.Equal(t, "Stopped with strategy 'Stop'", woc.wf.Status.Message)
	})
}

var suspendwf = `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: workflow-template-whalesay-template-z56dm
  namespace: default
spec:
  arguments:
    parameters:
    - name: message
      value: tt
  entrypoint: whalesay-template
  suspend: true
  workflowTemplateRef:
    name: workflow-template-whalesay-template
status:
  artifactRepositoryRef:
    default: true
  conditions:
  - status: "False"
    type: PodRunning
  finishedAt: null
  phase: Running
  progress: 0/0
  startedAt: "2021-05-13T22:56:17Z"
  storedTemplates:
    namespaced/workflow-template-whalesay-template/whalesay-template:
      container:
        args:
        - sleep
        command:
        - cowsay
        image: docker/whalesay
        name: ""
      name: whalesay-template
  storedWorkflowTemplateSpec:
    entrypoint: whalesay-template
    suspend: true
    templates:
    - container:
        args:
        - sleep
        command:
        - cowsay
        image: docker/whalesay
        name: ""
      name: whalesay-template
    volumes:
    - emptyDir: {}
      name: data
    workflowTemplateRef:
      name: workflow-template-whalesay-template
`

func TestSuspendResumeWorkflowTemplateRef(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(suspendwf)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf, wfv1.MustUnmarshalWorkflowTemplate(wfTmpl))
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	assert.True(t, *woc.wf.Status.StoredWorkflowSpec.Suspend)
	woc.wf.Spec.Suspend = nil
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)
	assert.Nil(t, woc.wf.Status.StoredWorkflowSpec.Suspend)
}

const wfTmplUpt = `
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: workflow-template-whalesay-template
  namespace: default
spec:
  templates:
  - name: hello-hello-hello
    steps:
    - - name: hello1
        template: whalesay
        arguments:
          parameters: [{name: message, value: "hello1"}]
    - - name: hello2a
        template: whalesay
        arguments:
          parameters: [{name: message, value: "hello2a"}]
      - name: hello2b
        template: whalesay
        arguments:
          parameters: [{name: message, value: "hello2b"}]

  - name: whalesay
    inputs:
      parameters:
      - name: message
    container:
      image: docker/whalesay
      command: [cowsay]
      args: ["{{inputs.parameters.message}}"]
`

func TestWorkflowTemplateUpdateScenario(t *testing.T) {

	wf := wfv1.MustUnmarshalWorkflow(wfWithTmplRef)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf, wfv1.MustUnmarshalWorkflowTemplate(wfTmpl))
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	assert.NotEmpty(t, woc.wf.Status.StoredWorkflowSpec)
	assert.NotEmpty(t, woc.wf.Status.StoredWorkflowSpec.Templates[0].Container)

	cancel, controller = newController(ctx, woc.wf, wfv1.MustUnmarshalWorkflowTemplate(wfTmplUpt))
	defer cancel()

	woc1 := newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc1.operate(ctx)
	assert.NotEmpty(t, woc1.wf.Status.StoredWorkflowSpec)
	assert.Equal(t, woc.wf.Status.StoredWorkflowSpec, woc1.wf.Status.StoredWorkflowSpec)
}

const wfTmplWithVol = `
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: workflow-template-whalesay-template-with-volume
  namespace: default
spec:
  volumeClaimTemplates:
  - metadata:
      name: workdir
    spec:
      accessModes: [ "ReadWriteOnce" ]
      resources:
        requests:
          storage: 1Gi
  entrypoint: whalesay-template
  templates:
  - name: whalesay-template
    container:
      image: docker/whalesay
      command: [cowsay]
      volumeMounts:
      - name: workdir
        mountPath: /mnt/vol
`

func TestWFTWithVol(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(wfTmplWithVol)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf, wfv1.MustUnmarshalWorkflowTemplate(wfTmpl))
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	pvc, err := controller.kubeclientset.CoreV1().PersistentVolumeClaims("default").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, pvc.Items, 1)
	makePodsPhase(ctx, woc, apiv1.PodSucceeded)
	woc.operate(ctx)
	pvc, err = controller.kubeclientset.CoreV1().PersistentVolumeClaims("default").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, pvc.Items)
}

const wfTmp = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: cluster-workflow-template-hello-world-
spec:
  entrypoint: whalesay-template
  arguments:
    parameters:
      - name: message
        value: "hello world"
  workflowTemplateRef:
    name: cluster-workflow-template-whalesay-template
    clusterScope: true
`

func TestSubmitWorkflowTemplateRefWithoutRBAC(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(wfTmp)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf, wfv1.MustUnmarshalWorkflowTemplate(wfTmpl))
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.controller.cwftmplInformer = nil
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowError, woc.wf.Status.Phase)
}

const wfTemplateHello = `
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: hello-world-template-global-arg
  namespace: default
spec:
  templates:
    - name: hello-world
      container:
        image: docker/whalesay
        command: [cowsay]
        args: ["{{workflow.parameters.global-parameter}}"]
`

const wfWithDynamicRef = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: hello-world-wf-global-arg-
  namespace: default
spec:
  entrypoint: whalesay
  arguments:
    parameters:
      - name: global-parameter
        value: hello
  templates:
    - name: whalesay
      steps:
        - - name: hello-world
            templateRef:
              name: '{{item.workflow-template}}'
              template: '{{item.template-name}}'
            withItems:
                - { workflow-template: 'hello-world-template-global-arg', template-name: 'hello-world'}
          - name: hello-world-dag
            template: diamond

    - name: diamond
      dag:
        tasks:
        - name: A
          templateRef:
            name: '{{item.workflow-template}}'
            template: '{{item.template-name}}'
          withItems:
              - { workflow-template: 'hello-world-template-global-arg', template-name: 'hello-world'}
`

func TestWorkflowTemplateWithDynamicRef(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wfv1.MustUnmarshalWorkflow(wfWithDynamicRef), wfv1.MustUnmarshalWorkflowTemplate(wfTemplateHello))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wfv1.MustUnmarshalWorkflow(wfWithDynamicRef), controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	assert.NotEmpty(t, pods.Items, "pod was not created successfully")
	pod := pods.Items[0]
	assert.Contains(t, pod.Name, "hello-world")
	assert.Equal(t, "docker/whalesay", pod.Spec.Containers[1].Image)
	assert.Contains(t, "hello", pod.Spec.Containers[1].Args[0])
	pod = pods.Items[1]
	assert.Contains(t, pod.Name, "hello-world")
	assert.Equal(t, "docker/whalesay", pod.Spec.Containers[1].Image)
	assert.Contains(t, "hello", pod.Spec.Containers[1].Args[0])
	makePodsPhase(ctx, woc, apiv1.PodSucceeded)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)
}

const wfTemplateWithPodMetadata = `
apiVersion: argoproj.io/v1alpha1
kind: ClusterWorkflowTemplate
metadata:
  name: workflow-template
spec:
  entrypoint: whalesay-template
  podMetadata:
    labels:
      workflow-template-label: hello
    annotations:
      all-pods-should-have-this: value
  arguments:
    parameters:
      - name: message
        value: hello world

  templates:
    - name: whalesay-template
      inputs:
        parameters:
          - name: message
      container:
        image: docker/whalesay
        command: [cowsay]
        args: ["{{inputs.parameters.message}}"]`

const wfWithTemplateRef = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: test-workflow
  namespace: argo-workflows-system
spec:
  podMetadata:
    labels:
      caller-label: hello
  entrypoint: start
  templates:
    - name: start
      steps:
        - - name: hello
            templateRef:
              name: workflow-template
              template: whalesay-template
              clusterScope: true
            arguments:
              parameters:
                - name: message
                  value: Hello Bug`

func TestWorkflowTemplateWithPodMetadata(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wfv1.MustUnmarshalWorkflow(wfWithTemplateRef), wfv1.MustUnmarshalClusterWorkflowTemplate(wfTemplateWithPodMetadata))
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wfv1.MustUnmarshalWorkflow(wfWithTemplateRef), controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	assert.NotEmpty(t, len(pods.Items) > 0, "pod was not created successfully")
	pod := pods.Items[0]
	assert.Contains(t, pod.Labels, "caller-label")
	assert.Contains(t, pod.Labels, "workflow-template-label")
	assert.Contains(t, pod.Annotations, "all-pods-should-have-this")
}
