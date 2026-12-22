package templateresolution

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	wfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func createWorkflowTemplate(ctx context.Context, wfClientset wfclientset.Interface, yamlStr string) error {
	wftmpl := unmarshalWftmpl(yamlStr)
	_, err := wfClientset.ArgoprojV1alpha1().WorkflowTemplates(metav1.NamespaceDefault).Create(ctx, wftmpl, metav1.CreateOptions{})
	if err != nil && apierr.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// Deprecated
func unmarshalWftmpl(yamlStr string) *wfv1.WorkflowTemplate {
	return wfv1.MustUnmarshalWorkflowTemplate(yamlStr)
}

func TestGetTemplateByName(t *testing.T) {
	wfClientset := fakewfclientset.NewClientset()
	wftmpl := unmarshalWftmpl("@testdata/context/base-workflow-template.yaml")
	ctx := logging.TestContext(t.Context())
	log := logging.RequireLoggerFromContext(ctx)
	tplCtx := NewContextFromClientSet(wfClientset.ArgoprojV1alpha1().WorkflowTemplates(metav1.NamespaceDefault), wfClientset.ArgoprojV1alpha1().ClusterWorkflowTemplates(), wftmpl, nil, log)

	tmpl, err := tplCtx.GetTemplateByName(ctx, "whalesay")
	require.NoError(t, err)
	assert.Equal(t, "whalesay", tmpl.Name)
	assert.NotNil(t, tmpl.Container)

	_, err = tplCtx.GetTemplateByName(ctx, "unknown")
	require.EqualError(t, err, "template unknown not found")
}

func TestGetTemplateFromRef(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wfClientset := fakewfclientset.NewClientset()
	err := createWorkflowTemplate(ctx, wfClientset, "@testdata/context/another-workflow-template.yaml")
	if err != nil {
		t.Fatal(err)
	}
	err = createWorkflowTemplate(ctx, wfClientset, "@testdata/context/some-workflow-template.yaml")
	if err != nil {
		t.Fatal(err)
	}
	wftmpl := unmarshalWftmpl("@testdata/context/base-workflow-template.yaml")
	log := logging.RequireLoggerFromContext(ctx)
	tplCtx := NewContextFromClientSet(wfClientset.ArgoprojV1alpha1().WorkflowTemplates(metav1.NamespaceDefault), wfClientset.ArgoprojV1alpha1().ClusterWorkflowTemplates(), wftmpl, nil, log)

	// Get the template of existing template reference.
	tmplRef := wfv1.TemplateRef{Name: "some-workflow-template", Template: "whalesay"}
	tmpl, err := tplCtx.GetTemplateFromRef(ctx, &tmplRef)
	require.NoError(t, err)
	assert.Equal(t, "whalesay", tmpl.Name)
	assert.NotNil(t, tmpl.Container)

	// Get the template of unexisting template reference.
	tmplRef = wfv1.TemplateRef{Name: "unknown-workflow-template", Template: "whalesay"}
	_, err = tplCtx.GetTemplateFromRef(ctx, &tmplRef)
	require.EqualError(t, err, "workflow template unknown-workflow-template not found")

	// Get the template of unexisting template name of existing template reference.
	tmplRef = wfv1.TemplateRef{Name: "some-workflow-template", Template: "unknown"}
	_, err = tplCtx.GetTemplateFromRef(ctx, &tmplRef)
	require.EqualError(t, err, "template unknown not found in workflow template some-workflow-template")
}

func TestGetTemplate(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wfClientset := fakewfclientset.NewClientset()
	err := createWorkflowTemplate(ctx, wfClientset, "@testdata/context/another-workflow-template.yaml")
	if err != nil {
		t.Fatal(err)
	}
	err = createWorkflowTemplate(ctx, wfClientset, "@testdata/context/some-workflow-template.yaml")
	if err != nil {
		t.Fatal(err)
	}
	wftmpl := unmarshalWftmpl("@testdata/context/base-workflow-template.yaml")
	log := logging.RequireLoggerFromContext(ctx)
	tplCtx := NewContextFromClientSet(wfClientset.ArgoprojV1alpha1().WorkflowTemplates(metav1.NamespaceDefault), wfClientset.ArgoprojV1alpha1().ClusterWorkflowTemplates(), wftmpl, nil, log)

	// Get the template of existing template name.
	tmplHolder := wfv1.WorkflowStep{Template: "whalesay"}
	tmpl, err := tplCtx.GetTemplate(ctx, &tmplHolder)
	require.NoError(t, err)
	assert.Equal(t, "whalesay", tmpl.Name)
	assert.NotNil(t, tmpl.Container)

	// Get the template of unexisting template name.
	tmplHolder = wfv1.WorkflowStep{Template: "unexisting"}
	_, err = tplCtx.GetTemplate(ctx, &tmplHolder)
	require.EqualError(t, err, "template unexisting not found")

	// Get the template of existing template reference.
	tmplHolder = wfv1.WorkflowStep{TemplateRef: &wfv1.TemplateRef{Name: "some-workflow-template", Template: "whalesay"}}
	tmpl, err = tplCtx.GetTemplate(ctx, &tmplHolder)
	require.NoError(t, err)
	assert.Equal(t, "whalesay", tmpl.Name)
	assert.NotNil(t, tmpl.Container)

	// Get the template of unexisting template reference.
	tmplHolder = wfv1.WorkflowStep{TemplateRef: &wfv1.TemplateRef{Name: "unknown-workflow-template", Template: "whalesay"}}
	_, err = tplCtx.GetTemplate(ctx, &tmplHolder)
	require.EqualError(t, err, "workflow template unknown-workflow-template not found")
}

func TestGetCurrentTemplateBase(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wfClientset := fakewfclientset.NewClientset()
	wftmpl := unmarshalWftmpl("@testdata/context/base-workflow-template.yaml")
	log := logging.RequireLoggerFromContext(ctx)
	tplCtx := NewContextFromClientSet(wfClientset.ArgoprojV1alpha1().WorkflowTemplates(metav1.NamespaceDefault), wfClientset.ArgoprojV1alpha1().ClusterWorkflowTemplates(), wftmpl, nil, log)

	// Get the template base of existing template name.
	tmplBase := tplCtx.GetCurrentTemplateBase()
	wftmpl, ok := tmplBase.(*wfv1.WorkflowTemplate)
	require.True(t, ok, "tmplBase is not a WorkflowTemplate")
	assert.Equal(t, "base-workflow-template", wftmpl.Name)
}

func TestWithTemplateHolder(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wfClientset := fakewfclientset.NewClientset()
	err := createWorkflowTemplate(ctx, wfClientset, "@testdata/context/another-workflow-template.yaml")
	if err != nil {
		t.Fatal(err)
	}
	err = createWorkflowTemplate(ctx, wfClientset, "@testdata/context/some-workflow-template.yaml")
	if err != nil {
		t.Fatal(err)
	}
	wftmpl := unmarshalWftmpl("@testdata/context/base-workflow-template.yaml")
	log := logging.RequireLoggerFromContext(ctx)
	tplCtx := NewContextFromClientSet(wfClientset.ArgoprojV1alpha1().WorkflowTemplates(metav1.NamespaceDefault), wfClientset.ArgoprojV1alpha1().ClusterWorkflowTemplates(), wftmpl, nil, log)

	var tmplGetter wfv1.TemplateHolder
	// Get the template base of existing template name.
	tmplHolder := wfv1.WorkflowStep{Template: "whalesay"}
	newCtx, err := tplCtx.WithTemplateHolder(ctx, &tmplHolder)
	require.NoError(t, err)
	tmplGetter, ok := newCtx.GetCurrentTemplateBase().(*wfv1.WorkflowTemplate)
	require.True(t, ok, "tmplBase is not a WorkflowTemplate")
	assert.Equal(t, "base-workflow-template", tmplGetter.GetName())

	// Get the template base of unexisting template name.
	tmplHolder = wfv1.WorkflowStep{Template: "unknown"}
	newCtx, err = tplCtx.WithTemplateHolder(ctx, &tmplHolder)
	require.NoError(t, err)
	tmplGetter, ok = newCtx.GetCurrentTemplateBase().(*wfv1.WorkflowTemplate)
	require.True(t, ok, "tmplBase is not a WorkflowTemplate")
	assert.Equal(t, "base-workflow-template", tmplGetter.GetName())

	// Get the template base of existing template reference.
	tmplHolder = wfv1.WorkflowStep{TemplateRef: &wfv1.TemplateRef{Name: "some-workflow-template", Template: "whalesay"}}
	newCtx, err = tplCtx.WithTemplateHolder(ctx, &tmplHolder)
	require.NoError(t, err)
	tmplGetter, ok = newCtx.GetCurrentTemplateBase().(*wfv1.WorkflowTemplate)
	require.True(t, ok, "tmplBase is not a WorkflowTemplate")
	assert.Equal(t, "some-workflow-template", tmplGetter.GetName())

	// Get the template base of unexisting template reference.
	tmplHolder = wfv1.WorkflowStep{TemplateRef: &wfv1.TemplateRef{Name: "unknown-workflow-template", Template: "whalesay"}}
	_, err = tplCtx.WithTemplateHolder(ctx, &tmplHolder)
	require.EqualError(t, err, "workflowtemplates.argoproj.io \"unknown-workflow-template\" not found")
}

func TestResolveTemplate(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wfClientset := fakewfclientset.NewClientset()
	err := createWorkflowTemplate(ctx, wfClientset, "@testdata/context/another-workflow-template.yaml")
	require.NoError(t, err)

	err = createWorkflowTemplate(ctx, wfClientset, "@testdata/context/some-workflow-template.yaml")
	require.NoError(t, err)

	wftmpl := unmarshalWftmpl("@testdata/context/base-workflow-template.yaml")
	log := logging.RequireLoggerFromContext(ctx)
	tplCtx := NewContextFromClientSet(wfClientset.ArgoprojV1alpha1().WorkflowTemplates(metav1.NamespaceDefault), wfClientset.ArgoprojV1alpha1().ClusterWorkflowTemplates(), wftmpl, nil, log)

	// Get the template of template name.
	tmplHolder := wfv1.WorkflowStep{Template: "whalesay"}
	tplCtx, tmpl, _, err := tplCtx.ResolveTemplate(ctx, &tmplHolder)
	require.NoError(t, err)
	wftmpl, ok := tplCtx.tmplBase.(*wfv1.WorkflowTemplate)
	require.True(t, ok, "tmplBase is not a WorkflowTemplate")
	assert.Equal(t, "base-workflow-template", wftmpl.Name)
	assert.Equal(t, "whalesay", tmpl.Name)

	var tmplGetter wfv1.TemplateHolder
	// Get the template of template reference.
	tmplHolder = wfv1.WorkflowStep{TemplateRef: &wfv1.TemplateRef{Name: "some-workflow-template", Template: "whalesay"}}
	tplCtx, tmpl, _, err = tplCtx.ResolveTemplate(ctx, &tmplHolder)
	require.NoError(t, err)

	tmplGetter, ok = tplCtx.tmplBase.(*wfv1.WorkflowTemplate)
	require.True(t, ok, "tmplBase is not a WorkflowTemplate")
	assert.Equal(t, "some-workflow-template", tmplGetter.GetName())
	assert.Equal(t, "whalesay", tmpl.Name)
	assert.NotNil(t, tmpl.Container)

	// Get the template of local nested template reference.
	tmplHolder = wfv1.WorkflowStep{TemplateRef: &wfv1.TemplateRef{Name: "some-workflow-template", Template: "local-whalesay"}}
	tplCtx, tmpl, _, err = tplCtx.ResolveTemplate(ctx, &tmplHolder)
	require.NoError(t, err)

	tmplGetter, ok = tplCtx.tmplBase.(*wfv1.WorkflowTemplate)
	require.True(t, ok, "tmplBase is not a WorkflowTemplate")
	assert.Equal(t, "some-workflow-template", tmplGetter.GetName())
	assert.Equal(t, "local-whalesay", tmpl.Name)
	assert.NotNil(t, tmpl.Steps)

	// Get the template of nested template reference.
	tmplHolder = wfv1.WorkflowStep{TemplateRef: &wfv1.TemplateRef{Name: "some-workflow-template", Template: "another-whalesay"}}
	tplCtx, tmpl, _, err = tplCtx.ResolveTemplate(ctx, &tmplHolder)
	require.NoError(t, err)

	tmplGetter, ok = tplCtx.tmplBase.(*wfv1.WorkflowTemplate)
	require.True(t, ok, "tmplBase is not a WorkflowTemplate")
	assert.Equal(t, "some-workflow-template", tmplGetter.GetName())
	assert.Equal(t, "another-whalesay", tmpl.Name)
	assert.NotNil(t, tmpl.Steps)

	// Get the template of template reference with arguments.
	tmplHolder = wfv1.WorkflowStep{
		TemplateRef: &wfv1.TemplateRef{Name: "some-workflow-template", Template: "whalesay-with-arguments"},
	}
	tplCtx, tmpl, _, err = tplCtx.ResolveTemplate(ctx, &tmplHolder)
	require.NoError(t, err)

	tmplGetter, ok = tplCtx.tmplBase.(*wfv1.WorkflowTemplate)
	require.True(t, ok, "tmplBase is not a WorkflowTemplate")
	assert.Equal(t, "some-workflow-template", tmplGetter.GetName())
	assert.Equal(t, "whalesay-with-arguments", tmpl.Name)

	// Get the template of nested template reference with arguments.
	tmplHolder = wfv1.WorkflowStep{
		TemplateRef: &wfv1.TemplateRef{Name: "some-workflow-template", Template: "nested-whalesay-with-arguments"},
	}
	tplCtx, tmpl, _, err = tplCtx.ResolveTemplate(ctx, &tmplHolder)
	require.NoError(t, err)

	tmplGetter, ok = tplCtx.tmplBase.(*wfv1.WorkflowTemplate)
	require.True(t, ok, "tmplBase is not a WorkflowTemplate")
	assert.Equal(t, "some-workflow-template", tmplGetter.GetName())
	assert.Equal(t, "nested-whalesay-with-arguments", tmpl.Name)
}

func TestWithTemplateBase(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wfClientset := fakewfclientset.NewClientset()
	wftmpl := unmarshalWftmpl("@testdata/context/base-workflow-template.yaml")
	log := logging.RequireLoggerFromContext(ctx)
	tplCtx := NewContextFromClientSet(wfClientset.ArgoprojV1alpha1().WorkflowTemplates(metav1.NamespaceDefault), wfClientset.ArgoprojV1alpha1().ClusterWorkflowTemplates(), wftmpl, nil, log)

	anotherWftmpl := unmarshalWftmpl("@testdata/context/another-workflow-template.yaml")

	// Get the template base of existing template name.
	newCtx := tplCtx.WithTemplateBase(anotherWftmpl)
	wftmpl, ok := newCtx.tmplBase.(*wfv1.WorkflowTemplate)
	require.True(t, ok, "tmplBase is not a WorkflowTemplate")
	assert.Equal(t, "another-workflow-template", wftmpl.Name)
}

func TestOnWorkflowTemplate(t *testing.T) {
	wfClientset := fakewfclientset.NewClientset()
	wftmpl := unmarshalWftmpl("@testdata/context/base-workflow-template.yaml")
	ctx := logging.TestContext(t.Context())
	log := logging.RequireLoggerFromContext(ctx)
	tplCtx := NewContextFromClientSet(wfClientset.ArgoprojV1alpha1().WorkflowTemplates(metav1.NamespaceDefault), wfClientset.ArgoprojV1alpha1().ClusterWorkflowTemplates(), wftmpl, nil, log)

	err := createWorkflowTemplate(ctx, wfClientset, "@testdata/context/another-workflow-template.yaml")
	require.NoError(t, err)

	// Get the template base of existing template name.
	newCtx, err := tplCtx.WithWorkflowTemplate(ctx, "another-workflow-template")
	require.NoError(t, err)
	tmpl := newCtx.tmplBase.GetTemplateByName("whalesay")
	assert.NotNil(t, tmpl)
}

// TestGetTemplateFromRefWithPodMetadataAndMissingTemplate tests the bug where
// GetTemplateFromRef causes a nil pointer dereference when:
// 1. A WorkflowTemplate has podMetadata defined
// 2. A templateRef references a template name that doesn't exist in that WorkflowTemplate
func TestGetTemplateFromRefWithPodMetadataAndMissingTemplate(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wfClientset := fakewfclientset.NewClientset()

	// Create a WorkflowTemplate with podMetadata but without the template "nonexistent"
	err := createWorkflowTemplate(ctx, wfClientset, "@testdata/context/pod-metadata.yaml")
	require.NoError(t, err)

	// Create a base workflow template to use as context
	baseWftmpl := unmarshalWftmpl("@testdata/context/base-workflow-template.yaml")
	log := logging.RequireLoggerFromContext(ctx)
	tplCtx := NewContextFromClientSet(
		wfClientset.ArgoprojV1alpha1().WorkflowTemplates(metav1.NamespaceDefault),
		wfClientset.ArgoprojV1alpha1().ClusterWorkflowTemplates(),
		baseWftmpl,
		nil,
		log,
	)

	// Try to get a template that doesn't exist from a WorkflowTemplate that HAS podMetadata
	tmplRef := wfv1.TemplateRef{
		Name:     "template-with-podmetadata",
		Template: "nonexistent-template",
	}

	_, err = tplCtx.GetTemplateFromRef(ctx, &tmplRef)

	require.Error(t, err)
	require.Contains(t, err.Error(), "template nonexistent-template not found in workflow template template-with-podmetadata")
}

// TestActorTemplateGetsNoPodMetadata checks that spec.podMetadata, which is
// for pods, is not merged into an actor template, found by name or by ref.
func TestActorTemplateGetsNoPodMetadata(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wfClientset := fakewfclientset.NewClientset()
	wftmpl := wfv1.MustUnmarshalWorkflowTemplate(`
metadata: {name: actors, namespace: default}
spec:
  podMetadata: {labels: {a: b}, annotations: {c: d}}
  templates:
  - name: actor
    actor: {command: ["true"]}
  - name: pod
    container: {image: alpine}
  - name: both # invalid, but if it is stored anyway it runs as a pod
    container: {image: alpine}
    actor: {command: ["true"]}
`)
	_, err := wfClientset.ArgoprojV1alpha1().WorkflowTemplates(metav1.NamespaceDefault).Create(ctx, wftmpl, metav1.CreateOptions{})
	require.NoError(t, err)
	tplCtx := NewContextFromClientSet(
		wfClientset.ArgoprojV1alpha1().WorkflowTemplates(metav1.NamespaceDefault),
		wfClientset.ArgoprojV1alpha1().ClusterWorkflowTemplates(),
		wftmpl,
		nil,
		logging.RequireLoggerFromContext(ctx),
	)
	podMetadata := wfv1.Metadata{Labels: map[string]string{"a": "b"}, Annotations: map[string]string{"c": "d"}}
	for name, want := range map[string]wfv1.Metadata{"actor": {}, "pod": podMetadata, "both": podMetadata} {
		byName, err := tplCtx.GetTemplateByName(ctx, name)
		require.NoError(t, err)
		assert.Equal(t, want, byName.Metadata, name)
		byRef, err := tplCtx.GetTemplateFromRef(ctx, &wfv1.TemplateRef{Name: "actors", Template: name})
		require.NoError(t, err)
		assert.Equal(t, want, byRef.Metadata, name)
	}
}

func TestGetTemplateFromRefWithTemplateMetadataAndPodMetadata(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wfClientset := fakewfclientset.NewClientset()

	err := createWorkflowTemplate(ctx, wfClientset, "@testdata/context/template-and-pod-metadata.yaml")
	require.NoError(t, err)

	baseWftmpl := unmarshalWftmpl("@testdata/context/base-workflow-template.yaml")
	log := logging.RequireLoggerFromContext(ctx)
	tplCtx := NewContextFromClientSet(
		wfClientset.ArgoprojV1alpha1().WorkflowTemplates(metav1.NamespaceDefault),
		wfClientset.ArgoprojV1alpha1().ClusterWorkflowTemplates(),
		baseWftmpl,
		nil,
		log,
	)

	tmplRef := wfv1.TemplateRef{
		Name:     "template-with-podmetadata",
		Template: "existing-template",
	}

	tmpl, err := tplCtx.GetTemplateFromRef(ctx, &tmplRef)
	require.NoError(t, err)

	assert.Equal(t, "bar", tmpl.Metadata.Labels["workflow-level-pod-label"])
	assert.Equal(t, "world", tmpl.Metadata.Labels["template-level-pod-label"])
	assert.Equal(t, "baz", tmpl.Metadata.Annotations["workflow-level-pod-annotation"])
	assert.Equal(t, "hello", tmpl.Metadata.Annotations["template-level-pod-annotation"])
}
