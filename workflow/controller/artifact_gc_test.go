package controller

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

var artgcWorkflow = `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  annotations:
    workflows.argoproj.io/pod-name-format: v2
  creationTimestamp: "2022-08-01T22:29:58Z"
  finalizers:
  - workflows.argoproj.io/artifact-gc
  generateName: two-artgc-
  generation: 12
  labels:
    workflows.argoproj.io/completed: "true"
    workflows.argoproj.io/phase: Succeeded
  name: two-artgc-8tcvt
  namespace: argo
  resourceVersion: "7738582"
  uid: 9fe40595-8612-4312-ba2c-d64bad1fb3ee
spec:
  activeDeadlineSeconds: 300
  arguments: {}
  artifactGC:
    podMetadata:
      annotations:
        annotation-key-1: annotation-value-1
        annotation-key-2: annotation-value-2
    serviceAccountName: default
    podSpecPatch: |
      containers:
      - name: main
        resources:
          limits:
            memory: 1G
  entrypoint: entrypoint
  podGC: {}
  podSpecPatch: |
    terminationGracePeriodSeconds: 3
  templates:
  - inputs: {}
    metadata: {}
    name: entrypoint
    outputs: {}
    steps:
    - - arguments: {}
        name: call-first
        template: first
    - - arguments: {}
        name: call-second
        template: second
  - container:
      args:
      - |
        echo "hello world" > /tmp/message
      command:
      - sh
      - -c
      image: argoproj/argosay:v2
      name: ""
      resources: {}
    inputs: {}
    metadata: {}
    name: first
    outputs:
      artifacts:
      - artifactGC:
          strategy: OnWorkflowCompletion
        name: first-on-completion-1
        path: /tmp/message
        s3:
          accessKeySecret:
            key: accesskey
            name: my-minio-cred-1
          bucket: my-bucket-2
          endpoint: minio:9000
          insecure: true
          key: first-on-completion-1
          secretKeySecret:
            key: secretkey
            name: my-minio-cred-1
      - artifactGC:
          podMetadata:
            annotations:
              annotation-key-1: annotation-value-3
          strategy: OnWorkflowCompletion
        name: first-on-completion-2
        path: /tmp/message
        s3:
          accessKeySecret:
            key: accesskey
            name: my-minio-cred-1
          bucket: my-bucket-3
          endpoint: minio:9000
          insecure: true
          key: first-on-completion-2
          secretKeySecret:
            key: secretkey
            name: my-minio-cred-1
  - archiveLocation:
      s3:
        accessKeySecret:
          key: accesskey
          name: my-minio-cred
        bucket: my-bucket-3
        endpoint: minio:9000
        insecure: true
        key: on-deletion
        secretKeySecret:
          key: secretkey
          name: my-minio-cred
    container:
      args:
      - |
        echo "hello world" > /tmp/message
      command:
      - sh
      - -c
      image: argoproj/argosay:v2
      name: ""
      resources: {}
    inputs: {}
    metadata: {}
    name: second
    outputs:
      artifacts:
      - artifactGC:
          strategy: OnWorkflowDeletion
        name: on-deletion
        path: /tmp/message
        s3:
          key: on-deletion
      - artifactGC:
          strategy: OnWorkflowCompletion
        name: second-on-completion
        path: /tmp/message
        s3:
          accessKeySecret:
            key: accesskey
            name: my-minio-cred-2
          bucket: my-bucket-3
          endpoint: minio:9000
          insecure: true
          key: second-on-completion
          secretKeySecret:
            key: secretkey
            name: my-minio-cred-2
status:
  artifactGCStatus:
  artifactRepositoryRef:
    artifactRepository:
      archiveLogs: true
      s3:
        accessKeySecret:
          key: accesskey
          name: my-minio-cred
        bucket: my-bucket
        endpoint: minio:9000
        insecure: true
        secretKeySecret:
          key: secretkey
          name: my-minio-cred
    configMap: artifact-repositories
    key: default-v1
    namespace: argo
  conditions:
  - status: "False"
    type: PodRunning
  - status: "True"
    type: Completed
  finishedAt: "2022-08-01T22:30:09Z"
  nodes:
    two-artgc-8tcvt:
      children:
      - two-artgc-8tcvt-292960257
      displayName: two-artgc-8tcvt
      finishedAt: "2022-08-01T22:30:09Z"
      id: two-artgc-8tcvt
      name: two-artgc-8tcvt
      outboundNodes:
      - two-artgc-8tcvt-1079173309
      phase: Succeeded
      progress: 2/2
      resourcesDuration:
        cpu: 7
        memory: 4
      startedAt: "2022-08-01T22:29:58Z"
      templateName: entrypoint
      templateScope: local/two-artgc-8tcvt
      type: Steps
    two-artgc-8tcvt-225996876:
      boundaryID: two-artgc-8tcvt
      children:
      - two-artgc-8tcvt-1079173309
      displayName: '[1]'
      finishedAt: "2022-08-01T22:30:09Z"
      id: two-artgc-8tcvt-225996876
      name: two-artgc-8tcvt[1]
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 4
        memory: 2
      startedAt: "2022-08-01T22:30:04Z"
      templateScope: local/two-artgc-8tcvt
      type: StepGroup
    two-artgc-8tcvt-292960257:
      boundaryID: two-artgc-8tcvt
      children:
      - two-artgc-8tcvt-802059674
      displayName: '[0]'
      finishedAt: "2022-08-01T22:30:04Z"
      id: two-artgc-8tcvt-292960257
      name: two-artgc-8tcvt[0]
      phase: Succeeded
      progress: 2/2
      resourcesDuration:
        cpu: 7
        memory: 4
      startedAt: "2022-08-01T22:29:58Z"
      templateScope: local/two-artgc-8tcvt
      type: StepGroup
    two-artgc-8tcvt-802059674:
      boundaryID: two-artgc-8tcvt
      children:
      - two-artgc-8tcvt-225996876
      displayName: call-first
      finishedAt: "2022-08-01T22:30:02Z"
      hostNodeName: k3d-k3s-default-server-0
      id: two-artgc-8tcvt-802059674
      name: two-artgc-8tcvt[0].call-first
      outputs:
        artifacts:
        - artifactGC:
            strategy: OnWorkflowCompletion
          name: first-on-completion-1
          path: /tmp/message
          s3:
            accessKeySecret:
              key: accesskey
              name: my-minio-cred-1
            bucket: my-bucket-2
            endpoint: minio:9000
            insecure: true
            key: first-on-completion-1
            secretKeySecret:
              key: secretkey
              name: my-minio-cred-1
        - artifactGC:
            podMetadata:
              annotations:
                annotation-key-1: annotation-value-3
            strategy: OnWorkflowCompletion
          name: first-on-completion-2
          path: /tmp/message
          s3:
            accessKeySecret:
              key: accesskey
              name: my-minio-cred-1
            bucket: my-bucket-3
            endpoint: minio:9000
            insecure: true
            key: first-on-completion-2
            secretKeySecret:
              key: secretkey
              name: my-minio-cred-1
        - name: main-logs
          s3:
            key: two-artgc-8tcvt/two-artgc-8tcvt-first-802059674/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 3
        memory: 2
      startedAt: "2022-08-01T22:29:58Z"
      templateName: first
      templateScope: local/two-artgc-8tcvt
      type: Pod
    two-artgc-8tcvt-1079173309:
      boundaryID: two-artgc-8tcvt
      displayName: call-second
      finishedAt: "2022-08-01T22:30:07Z"
      hostNodeName: k3d-k3s-default-server-0
      id: two-artgc-8tcvt-1079173309
      name: two-artgc-8tcvt[1].call-second
      outputs:
        artifacts:
        - artifactGC:
            strategy: OnWorkflowDeletion
          name: on-deletion
          path: /tmp/message
          s3:
            key: on-deletion
        - artifactGC:
            strategy: OnWorkflowCompletion
          name: second-on-completion
          path: /tmp/message
          s3:
            accessKeySecret:
              key: accesskey
              name: my-minio-cred-2
            bucket: my-bucket-3
            endpoint: minio:9000
            insecure: true
            key: second-on-completion
            secretKeySecret:
              key: secretkey
              name: my-minio-cred-2
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 4
        memory: 2
      startedAt: "2022-08-01T22:30:04Z"
      templateName: second
      templateScope: local/two-artgc-8tcvt
      type: Pod
  phase: Succeeded
  progress: 2/2
  resourcesDuration:
    cpu: 7
    memory: 4
  startedAt: "2022-08-01T22:29:58Z"

`

func TestProcessArtifactGCStrategy(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(artgcWorkflow)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.wf.Status.ArtifactGCStatus = &wfv1.ArtGCStatus{}

	err := woc.processArtifactGCStrategy(ctx, wfv1.ArtifactGCOnWorkflowCompletion)
	require.NoError(t, err)

	wfatcs := controller.wfclientset.ArgoprojV1alpha1().WorkflowArtifactGCTasks(woc.wf.GetNamespace())
	podcs := woc.controller.kubeclientset.CoreV1().Pods(woc.wf.GetNamespace())

	// verify that the expected WFATs and Pods get created

	///////////////////////////////////////////////////////////////////////////////////////////
	// Verify Pods
	///////////////////////////////////////////////////////////////////////////////////////////
	pods, err := podcs.List(ctx, metav1.ListOptions{})
	if err != nil {
		panic(err)
	}

	// We should have one Pod per:
	//  [ServiceAccount,PodMetadata]
	// and it should only consist of artifacts labeled with OnWorkflowCompletion

	assert.NotNil(t, pods)
	assert.Len(t, pods.Items, 2)
	var pod1 *corev1.Pod
	var pod2 *corev1.Pod
	for i, pod := range pods.Items {
		switch pod.Name {
		case "two-artgc-8tcvt-artgc-wfcomp-592587874":
			pod1 = &pods.Items[i]
		case "two-artgc-8tcvt-artgc-wfcomp-3953780960":
			pod2 = &pods.Items[i]
		default:
			assert.Fail(t, fmt.Sprintf("pod name '%s' doesn't match expected", pod.Name))
		}
	}

	assert.Condition(t, func() bool {
		return pod1 != nil && pod2 != nil
	})

	// For each Pod:
	//  verify ServiceAccount and Annotations
	//  verify that the right volume mounts get created
	//  verify patched pod spec
	// both Pods are recorded as awaiting recoup and the strategy is now processed
	assert.Equal(t, map[string]bool{pod1.Name: false, pod2.Name: false}, woc.wf.Status.ArtifactGCStatus.PodsRecouped)
	assert.True(t, woc.wf.Status.ArtifactGCStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowCompletion))

	assert.Equal(t, "default", pod1.Spec.ServiceAccountName)
	assert.Contains(t, pod1.Annotations, "annotation-key-1")
	assert.Equal(t, "annotation-value-1", pod1.Annotations["annotation-key-1"])
	volumesMap1 := make(map[string]struct{})
	for _, v := range pod1.Spec.Volumes {
		volumesMap1[v.Name] = struct{}{}
	}
	assert.Contains(t, volumesMap1, "my-minio-cred-1")
	assert.Contains(t, volumesMap1, "my-minio-cred-2")

	assert.Equal(t, "default", pod2.Spec.ServiceAccountName)
	assert.Contains(t, pod2.Annotations, "annotation-key-1")
	assert.Equal(t, "annotation-value-3", pod2.Annotations["annotation-key-1"])
	volumesMap2 := make(map[string]struct{})
	for _, v := range pod2.Spec.Volumes {
		volumesMap2[v.Name] = struct{}{}
	}
	assert.Contains(t, volumesMap2, "my-minio-cred-1")
	assert.NotContains(t, volumesMap2, "my-minio-cred-2")
	assert.Equal(t, "1G", pod1.Spec.Containers[0].Resources.Limits.Memory().String())

	///////////////////////////////////////////////////////////////////////////////////////////
	// Verify WorkflowArtifactGCTasks
	///////////////////////////////////////////////////////////////////////////////////////////
	wfats, err := wfatcs.List(ctx, metav1.ListOptions{}) //todo: add ListOptions if this works
	if err != nil {
		panic(err)
	}

	// We should have on WFAT per Pod (for now until we implement the capability to have multiple)

	assert.NotNil(t, wfats)
	assert.Len(t, wfats.Items, 2)

	var wfat1 *wfv1.WorkflowArtifactGCTask
	var wfat2 *wfv1.WorkflowArtifactGCTask
	for i, wfat := range wfats.Items {
		switch wfat.Name {
		case "two-artgc-8tcvt-artgc-wfcomp-592587874-0":
			wfat1 = &wfats.Items[i]
		case "two-artgc-8tcvt-artgc-wfcomp-3953780960-0":
			wfat2 = &wfats.Items[i]
		default:
			assert.Fail(t, fmt.Sprintf("WorkflowArtifactGCTask name '%s' doesn't match expected", wfat.Name))
		}
	}

	assert.Condition(t, func() bool {
		return wfat1 != nil && wfat2 != nil
	})

	// Verify that the ArchiveLocation and list of artifacts on each is correct
	assert.Contains(t, wfat1.Spec.ArtifactsByNode, "two-artgc-8tcvt-802059674")
	assert.Contains(t, wfat1.Spec.ArtifactsByNode["two-artgc-8tcvt-802059674"].Artifacts, "first-on-completion-1")
	assert.NotContains(t, wfat1.Spec.ArtifactsByNode["two-artgc-8tcvt-802059674"].Artifacts, "on-deletion")
	assert.Contains(t, wfat1.Spec.ArtifactsByNode, "two-artgc-8tcvt-1079173309")
	assert.Equal(t, "my-bucket-3", wfat1.Spec.ArtifactsByNode["two-artgc-8tcvt-1079173309"].ArchiveLocation.S3.Bucket)
	assert.Contains(t, wfat1.Spec.ArtifactsByNode["two-artgc-8tcvt-1079173309"].Artifacts, "second-on-completion")
	assert.NotContains(t, wfat1.Spec.ArtifactsByNode["two-artgc-8tcvt-1079173309"].Artifacts, "on-deletion")

	assert.Contains(t, wfat2.Spec.ArtifactsByNode, "two-artgc-8tcvt-802059674")
	assert.Contains(t, wfat2.Spec.ArtifactsByNode["two-artgc-8tcvt-802059674"].Artifacts, "first-on-completion-2")
	assert.NotContains(t, wfat2.Spec.ArtifactsByNode["two-artgc-8tcvt-802059674"].Artifacts, "on-deletion")
}

func TestArtifactGCPodInstanceIDLabel(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(artgcWorkflow)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()
	controller.Config.InstanceID = "testID"

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.wf.Status.ArtifactGCStatus = &wfv1.ArtGCStatus{}

	require.NoError(t, woc.processArtifactGCStrategy(ctx, wfv1.ArtifactGCOnWorkflowCompletion))

	pods, err := controller.kubeclientset.CoreV1().Pods(woc.wf.GetNamespace()).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, pods.Items)
	for _, pod := range pods.Items {
		assert.Equal(t, "testID", pod.Labels[common.LabelKeyControllerInstanceID], pod.Name)
		assert.NotContains(t, pod.Labels, common.EnvVarInstanceID, pod.Name)
	}
}

var artgcTask = `apiVersion: argoproj.io/v1alpha1
kind: WorkflowArtifactGCTask
metadata:
  creationTimestamp: "2022-08-03T20:29:01Z"
  generation: 1
  labels:
    workflows.argoproj.io/artifact-gc-pod: two-artgc-8tcvt-artgc-wfcomp-2166136261
  name: two-artgc-8tcvt-artgc-wfcomp-2166136261-0
  namespace: argo
  ownerReferences:
  - apiVersion: argoproj.io/v1alpha1
    blockOwnerDeletion: true
    controller: true
    kind: Workflow
    name: two-artgc-8tcvt
    uid: 98ecc84d-5aed-4bcd-bc9d-01daaa2b9948
  resourceVersion: "7950481"
  uid: 1a988e8b-25c3-45a2-8a71-3b75da48679d
spec:
  artifactsByNode:
    two-artgc-8tcvt-1079173309:
      archiveLocation:
        s3:
          accessKeySecret:
            key: accesskey
            name: my-minio-cred
          bucket: my-bucket-3
          endpoint: minio:9000
          insecure: true
          key: default-to-be-overridden
          secretKeySecret:
            key: secretkey
            name: my-minio-cred
      artifacts:
        second-on-completion:
          artifactGC:
            strategy: OnWorkflowCompletion
          name: second-on-completion
          path: /tmp/message
          s3:
            accessKeySecret:
              key: accesskey
              name: my-minio-cred
            bucket: my-bucket-2
            endpoint: minio:9000
            insecure: true
            key: second-on-completion
            secretKeySecret:
              key: secretkey
              name: my-minio-cred
    two-artgc-8tcvt-4033701975:
      archiveLocation:
        archiveLogs: true
        s3:
          accessKeySecret:
            key: accesskey
            name: my-minio-cred
          bucket: my-bucket
          endpoint: minio:9000
          insecure: true
          key: '{{workflow.name}}/{{pod.name}}'
          secretKeySecret:
            key: secretkey
            name: my-minio-cred
      artifacts:
        first-on-completion-2:
          name: first-on-completion-2
          path: /tmp/message
          s3:
            accessKeySecret:
              key: accesskey
              name: my-minio-cred
            bucket: my-bucket-3
            endpoint: minio:9000
            insecure: true
            key: first-on-completion-2
            secretKeySecret:
              key: secretkey
              name: my-minio-cred
        main-logs:
          name: main-logs
          s3:
            key: two-artgc-8tcvt/two-artgc-8tcvt-first-4033701975/main.log
status:
  artifactResultsByNode:
    two-artgc-8tcvt-1079173309:
      artifactResults:
        second-on-completion:
          name: second-on-completion
          success: true
    two-artgc-8tcvt-802059674:
      artifactResults:
        first-on-completion-2:
          name: first-on-completion-2
          success: false
          error: 'something went wrong'
        main-logs:
          name: main-logs
          success: true
`

func TestArtifactGCPodUsesControllerInstanceIDLabel(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(artgcWorkflow)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()
	const instanceID = "test-instance"
	controller.Config.InstanceID = instanceID

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.wf.Status.ArtifactGCStatus = &wfv1.ArtGCStatus{}

	err := woc.processArtifactGCStrategy(ctx, wfv1.ArtifactGCOnWorkflowCompletion)
	require.NoError(t, err)

	pods, err := woc.controller.kubeclientset.CoreV1().Pods(woc.wf.GetNamespace()).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, pods.Items, 2)
	for _, pod := range pods.Items {
		assert.Equal(t, instanceID, pod.Labels[common.LabelKeyControllerInstanceID])
		assert.NotContains(t, pod.Labels, common.EnvVarInstanceID)
	}
}

func TestProcessCompletedWorkflowArtifactGCTask(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(artgcWorkflow)
	wfat := wfv1.MustUnmarshalWorkflowArtifactGCTask(artgcTask)
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.wf.Status.ArtifactGCStatus = &wfv1.ArtGCStatus{}

	// verify that we update these Status fields:
	// - Artifact.Deleted
	// - Conditions

	_, err := woc.processCompletedWorkflowArtifactGCTask(ctx, wfat, "OnWorkflowCompletion")
	require.NoError(t, err)

	for _, expectedArtifact := range []struct {
		nodeName     string
		artifactName string
		deleted      bool
	}{
		{
			"two-artgc-8tcvt-1079173309",
			"second-on-completion",
			true,
		},
		{
			"two-artgc-8tcvt-802059674",
			"first-on-completion-2",
			false,
		},
		{
			"two-artgc-8tcvt-802059674",
			"main-logs",
			true,
		},
	} {
		node := woc.wf.Status.Nodes[expectedArtifact.nodeName]
		artifact := node.Outputs.Artifacts.GetArtifactByName(expectedArtifact.artifactName)
		if artifact == nil {
			panic(fmt.Sprintf("can't find artifact named %s in node %s", expectedArtifact.artifactName, expectedArtifact.nodeName))
		}
		assert.Equal(t, expectedArtifact.deleted, artifact.Deleted)

		if expectedArtifact.deleted {
			var gcFailureCondition *wfv1.Condition
			for i, condition := range woc.wf.Status.Conditions {
				if condition.Type == wfv1.ConditionTypeArtifactGCError {
					gcFailureCondition = &woc.wf.Status.Conditions[i]
					break
				}
			}
			assert.NotNil(t, gcFailureCondition)
			assert.Equal(t, metav1.ConditionTrue, gcFailureCondition.Status)
			assert.Contains(t, gcFailureCondition.Message, "something went wrong")
		}
	}
}

func TestWorkflowHasArtifactGC(t *testing.T) {
	tests := []struct {
		name                      string
		workflowArtGCStrategySpec string
		artifactGCStrategySpec    string
		expectedResult            bool
	}{
		{
			name: "WorkflowSpecGC_Completion",
			workflowArtGCStrategySpec: `
              artifactGC:
                strategy: OnWorkflowCompletion`,
			artifactGCStrategySpec: "",
			expectedResult:         true,
		},
		{
			name:                      "ArtifactSpecGC_Completion",
			workflowArtGCStrategySpec: "",
			artifactGCStrategySpec: `
                      artifactGC:
                        strategy: OnWorkflowCompletion`,
			expectedResult: true,
		},
		{
			name: "WorkflowSpecGC_Deletion",
			workflowArtGCStrategySpec: `
              artifactGC:
                strategy: OnWorkflowDeletion`,
			artifactGCStrategySpec: "",
			expectedResult:         true,
		},
		{
			name:                      "ArtifactSpecGC_Deletion",
			workflowArtGCStrategySpec: "",
			artifactGCStrategySpec: `
                      artifactGC:
                        strategy: OnWorkflowDeletion`,
			expectedResult: true,
		},
		{
			name:                      "NoGC",
			workflowArtGCStrategySpec: "",
			artifactGCStrategySpec:    "",
			expectedResult:            false,
		},
		{
			name: "WorkflowSpecGC_None",
			workflowArtGCStrategySpec: `
              artifactGC:
                strategy: ""`,
			artifactGCStrategySpec: "",
			expectedResult:         false,
		},
		{
			name: "ArtifactSpecGC_None",
			workflowArtGCStrategySpec: `
              artifactGC:
                strategy: OnWorkflowDeletion`,
			artifactGCStrategySpec: `
                      artifactGC:
                        strategy: Never`,
			expectedResult: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workflowSpec := fmt.Sprintf(`
            apiVersion: argoproj.io/v1alpha1
            kind: Workflow
            metadata:
              generateName: artifact-passing-
            spec:
              entrypoint: whalesay
              %s
              templates:
              - name: whalesay
                container:
                  image: docker/whalesay:latest
                  command: [sh, -c]
                  args: ["sleep 1; cowsay hello world | tee /tmp/hello_world.txt"]
                outputs:
                  artifacts:
                    - name: out
                      path: /out
                      s3:
                        key: out
                        %s`, tt.workflowArtGCStrategySpec, tt.artifactGCStrategySpec)

			wf := wfv1.MustUnmarshalWorkflow(workflowSpec)
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx, wf)
			defer cancel()
			woc := newWorkflowOperationCtx(ctx, wf, controller)

			hasArtifact := woc.HasArtifactGC()

			assert.Equal(t, tt.expectedResult, hasArtifact)
		})
	}
}

func TestArtifactGCPodWithPlugins(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	// Create a workflow with plugin artifacts
	wf := &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-artgc-plugins",
			Namespace: "default",
			Labels: map[string]string{
				common.LabelKeyCompleted: "true",
			},
		},
		Spec: wfv1.WorkflowSpec{
			Entrypoint: "test-template",
			Templates: []wfv1.Template{
				{
					Name: "test-template",
					Container: &corev1.Container{
						Image: "hello-world",
					},
					Outputs: wfv1.Outputs{
						Artifacts: []wfv1.Artifact{
							{
								Name: "plugin-artifact-1",
								Path: "/tmp/output1.txt",
								ArtifactLocation: wfv1.ArtifactLocation{
									Plugin: &wfv1.PluginArtifact{
										Name: "test-plugin",
									},
								},
								ArtifactGC: &wfv1.ArtifactGC{
									Strategy: wfv1.ArtifactGCOnWorkflowCompletion,
								},
							},
							{
								Name: "plugin-artifact-2",
								Path: "/tmp/output2.txt",
								ArtifactLocation: wfv1.ArtifactLocation{
									Plugin: &wfv1.PluginArtifact{
										Name: "another-plugin",
									},
								},
								ArtifactGC: &wfv1.ArtifactGC{
									Strategy: wfv1.ArtifactGCOnWorkflowCompletion,
								},
							},
						},
					},
				},
			},
		},
		Status: wfv1.WorkflowStatus{
			Nodes: map[string]wfv1.NodeStatus{
				"test-node-id": {
					ID:           "test-node-id",
					Type:         wfv1.NodeTypePod,
					TemplateName: "test-template",
					Outputs: &wfv1.Outputs{
						Artifacts: []wfv1.Artifact{
							{
								Name: "plugin-artifact-1",
								Path: "/tmp/output1.txt",
								ArtifactLocation: wfv1.ArtifactLocation{
									Plugin: &wfv1.PluginArtifact{
										Name: "test-plugin",
									},
								},
								ArtifactGC: &wfv1.ArtifactGC{
									Strategy: wfv1.ArtifactGCOnWorkflowCompletion,
								},
							},
							{
								Name: "plugin-artifact-2",
								Path: "/tmp/output2.txt",
								ArtifactLocation: wfv1.ArtifactLocation{
									Plugin: &wfv1.PluginArtifact{
										Name: "another-plugin",
									},
								},
								ArtifactGC: &wfv1.ArtifactGC{
									Strategy: wfv1.ArtifactGCOnWorkflowCompletion,
								},
							},
						},
					},
				},
			},
		},
	}

	cancel, controller := newController(ctx, wf)
	defer cancel()

	// Configure artifact drivers
	controller.Config.ArtifactDrivers = []config.ArtifactDriver{
		{
			Name:  "test-plugin",
			Image: "busybox",
		},
		{
			Name:  "another-plugin",
			Image: "alpine",
		},
	}
	controller.Config.Images = map[string]config.Image{
		"busybox": {
			Entrypoint: []string{"/plugin-server"},
		},
		"alpine": {
			Entrypoint: []string{"/plugin-server"},
		},
	}

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.wf.Status.ArtifactGCStatus = &wfv1.ArtGCStatus{}

	// Set up artifact repository (needed for GC to work)
	repo := &wfv1.ArtifactRepository{
		S3: &wfv1.S3ArtifactRepository{
			S3Bucket: wfv1.S3Bucket{
				Bucket: "test-bucket",
			},
		},
	}
	setArtifactRepository(controller, repo)
	woc.artifactRepository = repo

	// Process the artifact GC strategy
	err := woc.processArtifactGCStrategy(ctx, wfv1.ArtifactGCOnWorkflowCompletion)
	require.NoError(t, err)

	// Get the created pod
	pods, err := controller.kubeclientset.CoreV1().Pods(wf.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, pods.Items, 1)

	pod := &pods.Items[0]

	// Verify the pod has the expected containers: main + 2 plugin sidecars
	require.Len(t, pod.Spec.Containers, 3)

	// Find plugin sidecar containers
	var testPluginSidecar, anotherPluginSidecar *corev1.Container
	var mainContainer *corev1.Container

	for _, c := range pod.Spec.Containers {
		switch c.Name {
		case common.ArtifactPluginSidecarPrefix + "test-plugin":
			testPluginSidecar = &c
		case common.ArtifactPluginSidecarPrefix + "another-plugin":
			anotherPluginSidecar = &c
		case common.MainContainerName:
			mainContainer = &c
		}
	}

	// Verify both plugin sidecars exist with correct images
	require.NotNil(t, testPluginSidecar, "test-plugin sidecar not found")
	assert.Equal(t, "busybox", testPluginSidecar.Image)

	require.NotNil(t, anotherPluginSidecar, "another-plugin sidecar not found")
	assert.Equal(t, "alpine", anotherPluginSidecar.Image)

	require.NotNil(t, mainContainer, "main container not found")

	// Verify plugin volumes exist
	testPluginVolume := wfv1.ArtifactPluginName("test-plugin").Volume()
	anotherPluginVolume := wfv1.ArtifactPluginName("another-plugin").Volume()
	assert.Contains(t, pod.Spec.Volumes, testPluginVolume)
	assert.Contains(t, pod.Spec.Volumes, anotherPluginVolume)

	// Verify plugin volume mounts on main container
	testPluginMount := wfv1.ArtifactPluginName("test-plugin").VolumeMount()
	anotherPluginMount := wfv1.ArtifactPluginName("another-plugin").VolumeMount()
	assert.Contains(t, mainContainer.VolumeMounts, testPluginMount)
	assert.Contains(t, mainContainer.VolumeMounts, anotherPluginMount)

	// Verify plugin names environment variable
	var pluginNamesEnv *corev1.EnvVar
	for _, env := range mainContainer.Env {
		if env.Name == common.EnvVarArtifactPluginNames {
			pluginNamesEnv = &env
			break
		}
	}
	require.NotNil(t, pluginNamesEnv, "Plugin names env var not found")
	assert.Contains(t, pluginNamesEnv.Value, common.ArtifactPluginSidecarPrefix+"test-plugin")
	assert.Contains(t, pluginNamesEnv.Value, common.ArtifactPluginSidecarPrefix+"another-plugin")

	// Verify main container has artifact delete command
	assert.Contains(t, mainContainer.Args, "artifact")
	assert.Contains(t, mainContainer.Args, "delete")
}

// failPodCreates makes the fake kube client reject creation of pods whose name matches. The returned func lifts the
// rejection again.
func failPodCreates(controller *WorkflowController, match func(name string) bool) func() {
	kube := controller.kubeclientset.(*fake.Clientset)
	kube.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pod := action.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		if match(pod.Name) {
			return true, nil, errors.New("pod creation denied")
		}
		return false, nil, nil
	})
	return func() { kube.ReactionChain = kube.ReactionChain[1:] }
}

func failTaskCreates(controller *WorkflowController) func() {
	wfclient := controller.wfclientset.(*fakewfclientset.Clientset)
	wfclient.PrependReactor("create", "workflowartifactgctasks", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("task creation denied")
	})
	return func() { wfclient.ReactionChain = wfclient.ReactionChain[1:] }
}

// assignTaskUIDs makes the fake workflow client give every created WorkflowArtifactGCTask a UID, as the API server
// would, so that owner references built from stored tasks can be told apart from ones built from unsaved objects.
func assignTaskUIDs(controller *WorkflowController) {
	wfclient := controller.wfclientset.(*fakewfclientset.Clientset)
	wfclient.PrependReactor("create", "workflowartifactgctasks", func(action k8stesting.Action) (bool, runtime.Object, error) {
		task := action.(k8stesting.CreateAction).GetObject().(*wfv1.WorkflowArtifactGCTask)
		task.UID = types.UID("uid-" + task.Name)
		return false, nil, nil
	})
}

// every GC pod must be owned by the stored tasks, otherwise the API server rejects it for an empty owner UID
func assertArtGCPodsOwnedByStoredTasks(t *testing.T, woc *wfOperationCtx) {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	pods, err := woc.controller.kubeclientset.CoreV1().Pods(woc.wf.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	for _, pod := range pods.Items {
		require.NotEmpty(t, pod.OwnerReferences, pod.Name)
		for _, owner := range pod.OwnerReferences {
			assert.Equal(t, types.UID("uid-"+owner.Name), owner.UID, "pod %s owner %s", pod.Name, owner.Name)
		}
	}
}

func artGCErrorCondition(woc *wfOperationCtx) *wfv1.Condition {
	for i, condition := range woc.wf.Status.Conditions {
		if condition.Type == wfv1.ConditionTypeArtifactGCError {
			return &woc.wf.Status.Conditions[i]
		}
	}
	return nil
}

func countArtGCPodsAndTasks(t *testing.T, woc *wfOperationCtx) (int, int) {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	pods, err := woc.controller.kubeclientset.CoreV1().Pods(woc.wf.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	tasks, err := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowArtifactGCTasks(woc.wf.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	return len(pods.Items), len(tasks.Items)
}

// a completed artgcWorkflow whose completion strategy is due, with the retry window still open
func newArtGCRetryWoc(t *testing.T, finishedAgo time.Duration) (*wfOperationCtx, func()) {
	t.Helper()
	wf := wfv1.MustUnmarshalWorkflow(artgcWorkflow)
	wf.Status.FinishedAt = metav1.NewTime(time.Now().Add(-finishedAgo))
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	controller.artifactGCRetryWindow = time.Hour
	assignTaskUIDs(controller)
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.wf.Status.ArtifactGCStatus = &wfv1.ArtGCStatus{}
	return woc, cancel
}

func TestArtifactGCStrategyRetriedAfterPodCreateFailure(t *testing.T) {
	woc, cancel := newArtGCRetryWoc(t, time.Minute)
	defer cancel()
	ctx := logging.TestContext(t.Context())
	allow := failPodCreates(woc.controller, func(string) bool { return true })

	require.Error(t, woc.garbageCollectArtifacts(ctx))
	gcStatus := woc.wf.Status.ArtifactGCStatus
	assert.False(t, gcStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowCompletion), "strategy must stay unprocessed after a failure")
	assert.Empty(t, gcStatus.PodsRecouped)
	require.NotNil(t, artGCErrorCondition(woc))
	assert.Contains(t, artGCErrorCondition(woc).Message, "OnWorkflowCompletion: failed to create pod: pod creation denied")
	assert.Contains(t, woc.wf.Finalizers, common.FinalizerArtifactGC)

	allow()
	require.NoError(t, woc.garbageCollectArtifacts(ctx))
	assert.True(t, gcStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowCompletion))
	assert.Len(t, gcStatus.PodsRecouped, 2)
	assert.Nil(t, artGCErrorCondition(woc), "start failure condition must be cleared once the strategy starts")
	pods, tasks := countArtGCPodsAndTasks(t, woc)
	assert.Equal(t, 2, pods)
	assert.Equal(t, 2, tasks, "retry must not create duplicate tasks")
	assertArtGCPodsOwnedByStoredTasks(t, woc)
}

func TestArtifactGCStrategyRetriedAfterTaskCreateFailure(t *testing.T) {
	woc, cancel := newArtGCRetryWoc(t, time.Minute)
	defer cancel()
	ctx := logging.TestContext(t.Context())
	allow := failTaskCreates(woc.controller)

	require.Error(t, woc.garbageCollectArtifacts(ctx))
	assert.False(t, woc.wf.Status.ArtifactGCStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowCompletion))
	assert.Contains(t, artGCErrorCondition(woc).Message, "task creation denied")
	pods, tasks := countArtGCPodsAndTasks(t, woc)
	assert.Equal(t, 0, pods)
	assert.Equal(t, 0, tasks)

	allow()
	require.NoError(t, woc.garbageCollectArtifacts(ctx))
	assert.True(t, woc.wf.Status.ArtifactGCStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowCompletion))
	pods, tasks = countArtGCPodsAndTasks(t, woc)
	assert.Equal(t, 2, pods)
	assert.Equal(t, 2, tasks)
	assertArtGCPodsOwnedByStoredTasks(t, woc)
}

func TestArtifactGCStrategyPartialFailureRetriesOnlyTheMissingPod(t *testing.T) {
	woc, cancel := newArtGCRetryWoc(t, time.Minute)
	defer cancel()
	ctx := logging.TestContext(t.Context())
	const failing = "two-artgc-8tcvt-artgc-wfcomp-3953780960"
	allow := failPodCreates(woc.controller, func(name string) bool { return name == failing })

	require.Error(t, woc.garbageCollectArtifacts(ctx))
	gcStatus := woc.wf.Status.ArtifactGCStatus
	assert.False(t, gcStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowCompletion))
	assert.NotContains(t, gcStatus.PodsRecouped, failing)
	// pods are created in map order, so the other pod may or may not have been created before the failure
	pods, _ := countArtGCPodsAndTasks(t, woc)
	assert.LessOrEqual(t, pods, 1)
	assert.Len(t, gcStatus.PodsRecouped, pods, "every created pod must be recorded")

	allow()
	require.NoError(t, woc.garbageCollectArtifacts(ctx))
	assert.True(t, gcStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowCompletion))
	assert.Len(t, gcStatus.PodsRecouped, 2)
	pods, tasks := countArtGCPodsAndTasks(t, woc)
	assert.Equal(t, 2, pods)
	assert.Equal(t, 2, tasks)
	assertArtGCPodsOwnedByStoredTasks(t, woc)
}

func TestArtifactGCStrategyAbandonedAfterRetryWindow(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("forceFinalizerRemoval=%v", force), func(t *testing.T) {
			// finished long before the window, so the first failure is past the window already
			woc, cancel := newArtGCRetryWoc(t, 2*time.Hour)
			defer cancel()
			woc.execWf.Spec.ArtifactGC.ForceFinalizerRemoval = force
			ctx := logging.TestContext(t.Context())
			defer failPodCreates(woc.controller, func(string) bool { return true })()
			gcStatus := woc.wf.Status.ArtifactGCStatus

			// the first failure is never abandoned, however old the workflow is: there has been no real attempt yet
			require.Error(t, woc.garbageCollectArtifacts(ctx))
			assert.False(t, gcStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowCompletion))
			assert.Contains(t, woc.wf.Finalizers, common.FinalizerArtifactGC)

			// the second failure, past the window, abandons the strategy; the finalizer stays either way,
			// because the fixture has an OnWorkflowDeletion artifact whose GC has not had its chance yet
			require.NoError(t, woc.garbageCollectArtifacts(ctx))
			assert.True(t, gcStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowCompletion))
			assert.Empty(t, gcStatus.PodsRecouped)
			require.NotNil(t, artGCErrorCondition(woc))
			assert.Contains(t, artGCErrorCondition(woc).Message, "OnWorkflowCompletion: abandoned after retrying for 1h0m0s: failed to create pod: pod creation denied")
			assert.Contains(t, woc.wf.Finalizers, common.FinalizerArtifactGC)

			// deletion makes the deletion strategy due; it fails, retries, and is abandoned in turn
			deleted := metav1.NewTime(time.Now().Add(-2 * time.Hour))
			woc.wf.DeletionTimestamp = &deleted
			require.Error(t, woc.garbageCollectArtifacts(ctx), "first deletion-strategy failure must retry")
			assert.False(t, gcStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowDeletion))
			assert.Contains(t, woc.wf.Finalizers, common.FinalizerArtifactGC)

			require.NoError(t, woc.garbageCollectArtifacts(ctx))
			assert.True(t, gcStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowDeletion))
			if force {
				assert.NotContains(t, woc.wf.Finalizers, common.FinalizerArtifactGC, "force must release the workflow once every strategy has been abandoned")
			} else {
				assert.Contains(t, woc.wf.Finalizers, common.FinalizerArtifactGC)
			}
		})
	}
}

// A repeat of an identical start failure must be write-free: no updated flag, no new event, condition untouched.
// Anything else lets persistUpdates' unconditional 5s finalizer requeue outrun artifactGCRetryDelay, retrying the
// failing create every few seconds instead of once per delay (#16897 review)
func TestArtifactGCRepeatFailureIsWriteFree(t *testing.T) {
	woc, cancel := newArtGCRetryWoc(t, time.Minute)
	defer cancel()
	ctx := logging.TestContext(t.Context())
	failPodCreates(woc.controller, func(string) bool { return true })
	events := woc.controller.eventRecorderManager.(*testEventRecorderManager).eventRecorder.Events

	// the first failure records the condition and one event, and must be persisted
	require.Error(t, woc.garbageCollectArtifacts(ctx))
	assert.True(t, woc.updated)
	assert.Len(t, events, 1)
	first := *artGCErrorCondition(woc)

	// the next reconcile fails identically: nothing to write, only the delayed requeue
	<-events
	woc.updated = false
	require.Error(t, woc.garbageCollectArtifacts(ctx))
	assert.False(t, woc.updated, "an identical failure must not trigger a Workflow update")
	assert.Empty(t, events)
	assert.Equal(t, first, *artGCErrorCondition(woc))
}

// A workflow whose artifacts all use OnWorkflowDeletion must keep the finalizer at completion, even with
// forceFinalizerRemoval: nothing has failed, deletion GC just hasn't had its chance yet (#16897 review)
func TestArtifactGCDeletionOnlyKeepsFinalizerUntilDeletion(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(strings.ReplaceAll(artgcWorkflow, "OnWorkflowCompletion", "OnWorkflowDeletion"))
	wf.Status.FinishedAt = metav1.NewTime(time.Now().Add(-time.Minute))
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()
	controller.artifactGCRetryWindow = time.Hour
	assignTaskUIDs(controller)
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.wf.Status.ArtifactGCStatus = &wfv1.ArtGCStatus{}
	woc.execWf.Spec.ArtifactGC.ForceFinalizerRemoval = true

	// completion: the completion strategy finds nothing and is marked processed, but the finalizer must survive
	require.NoError(t, woc.garbageCollectArtifacts(ctx))
	assert.True(t, woc.wf.Status.ArtifactGCStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowCompletion))
	pods, _ := countArtGCPodsAndTasks(t, woc)
	assert.Equal(t, 0, pods)
	assert.Contains(t, woc.wf.Finalizers, common.FinalizerArtifactGC)

	// deletion: the deletion strategy becomes due and its pods are created
	deleted := metav1.Now()
	woc.wf.DeletionTimestamp = &deleted
	require.NoError(t, woc.garbageCollectArtifacts(ctx))
	assert.True(t, woc.wf.Status.ArtifactGCStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowDeletion))
	pods, _ = countArtGCPodsAndTasks(t, woc)
	assert.Positive(t, pods, "deletion GC must actually run")
	assert.Contains(t, woc.wf.Finalizers, common.FinalizerArtifactGC, "kept until the pods are recouped")
}

// With mixed strategies, recouping the completion pods must not let force remove the finalizer while
// OnWorkflowDeletion artifacts still await deletion (pre-existing hole, fixed alongside the above)
func TestArtifactGCMixedStrategiesKeepFinalizerUntilDeletion(t *testing.T) {
	woc, cancel := newArtGCRetryWoc(t, time.Minute)
	defer cancel()
	woc.execWf.Spec.ArtifactGC.ForceFinalizerRemoval = true
	ctx := logging.TestContext(t.Context())

	require.NoError(t, woc.garbageCollectArtifacts(ctx))
	require.NotEmpty(t, woc.wf.Status.ArtifactGCStatus.PodsRecouped)
	for podName := range woc.wf.Status.ArtifactGCStatus.PodsRecouped {
		woc.wf.Status.ArtifactGCStatus.SetArtifactGCPodRecouped(podName, true)
	}

	require.NoError(t, woc.processArtifactGCCompletion(ctx))
	assert.Contains(t, woc.wf.Finalizers, common.FinalizerArtifactGC, "deletion artifact still awaits deletion")
}

func TestArtifactGCForceFinalizerRemovalWaitsForDueStrategies(t *testing.T) {
	woc, cancel := newArtGCRetryWoc(t, time.Minute)
	defer cancel()
	woc.execWf.Spec.ArtifactGC.ForceFinalizerRemoval = true
	ctx := logging.TestContext(t.Context())

	// completion strategy is due but has not been started, so nothing has been recorded yet
	require.NoError(t, woc.processArtifactGCCompletion(ctx))
	assert.Contains(t, woc.wf.Finalizers, common.FinalizerArtifactGC)
}
