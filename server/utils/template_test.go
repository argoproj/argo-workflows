package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfv1 "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

func TestGetWorkflowSpecHolder(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	repoRef := &wfv1.ArtifactRepositoryRef{ConfigMap: "my-repos"}
	spec := wfv1.WorkflowSpec{
		Arguments:             wfv1.Arguments{Artifacts: wfv1.Artifacts{{Name: "input-artifact"}}},
		ArtifactRepositoryRef: repoRef,
	}
	meta := func(namespace, instanceID string) metav1.ObjectMeta {
		m := metav1.ObjectMeta{Name: "my-tmpl", Namespace: namespace}
		if instanceID != "" {
			m.Labels = map[string]string{common.LabelKeyControllerInstanceID: instanceID}
		}
		return m
	}
	client := fakewfv1.NewClientset(
		&wfv1.WorkflowTemplate{ObjectMeta: meta("my-ns", ""), Spec: spec},
		&wfv1.WorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "other-instance", Namespace: "my-ns", Labels: map[string]string{common.LabelKeyControllerInstanceID: "other-instanceid"}}},
		&wfv1.ClusterWorkflowTemplate{ObjectMeta: meta("", ""), Spec: spec},
		&wfv1.ClusterWorkflowTemplate{ObjectMeta: metav1.ObjectMeta{Name: "other-instance", Labels: map[string]string{common.LabelKeyControllerInstanceID: "other-instanceid"}}},
	)
	instanceIDService := instanceid.NewService("")

	t.Run("gets a WorkflowTemplate from the namespace", func(t *testing.T) {
		tmpl, err := GetWorkflowSpecHolder(ctx, client, instanceIDService, false, "my-ns", "my-tmpl")
		require.NoError(t, err)
		assert.IsType(t, &wfv1.WorkflowTemplate{}, tmpl)
		assert.Equal(t, "my-ns", tmpl.GetNamespace())
		assert.Equal(t, "input-artifact", tmpl.GetWorkflowSpec().Arguments.Artifacts[0].Name)
		assert.Equal(t, repoRef, tmpl.GetWorkflowSpec().ArtifactRepositoryRef)
	})

	t.Run("gets a ClusterWorkflowTemplate whatever the namespace", func(t *testing.T) {
		tmpl, err := GetWorkflowSpecHolder(ctx, client, instanceIDService, true, "another-ns", "my-tmpl")
		require.NoError(t, err)
		assert.IsType(t, &wfv1.ClusterWorkflowTemplate{}, tmpl)
		assert.Equal(t, "input-artifact", tmpl.GetWorkflowSpec().Arguments.Artifacts[0].Name)
		assert.Equal(t, repoRef, tmpl.GetWorkflowSpec().ArtifactRepositoryRef)
	})

	t.Run("does not look in the namespace for a ClusterWorkflowTemplate", func(t *testing.T) {
		_, err := GetWorkflowSpecHolder(ctx, client, instanceIDService, false, "another-ns", "my-tmpl")
		require.Error(t, err)
		assert.True(t, apierr.IsNotFound(err))
	})

	t.Run("returns the Get error unchanged", func(t *testing.T) {
		for _, clusterScope := range []bool{false, true} {
			tmpl, err := GetWorkflowSpecHolder(ctx, client, instanceIDService, clusterScope, "my-ns", "missing")
			require.Error(t, err)
			assert.True(t, apierr.IsNotFound(err))
			require.NotErrorIs(t, err, ErrTemplateNotManaged)
			assert.Nil(t, tmpl)
		}
	})

	t.Run("rejects a template of another instance ID", func(t *testing.T) {
		for _, clusterScope := range []bool{false, true} {
			tmpl, err := GetWorkflowSpecHolder(ctx, client, instanceIDService, clusterScope, "my-ns", "other-instance")
			require.ErrorIs(t, err, ErrTemplateNotManaged)
			assert.Nil(t, tmpl)
		}
	})

	t.Run("accepts a template labelled with this instance ID", func(t *testing.T) {
		labelled := fakewfv1.NewClientset(&wfv1.ClusterWorkflowTemplate{ObjectMeta: meta("", "my-instanceid"), Spec: spec})

		tmpl, err := GetWorkflowSpecHolder(ctx, labelled, instanceid.NewService("my-instanceid"), true, "", "my-tmpl")
		require.NoError(t, err)
		assert.Equal(t, "my-tmpl", tmpl.GetName())

		_, err = GetWorkflowSpecHolder(ctx, labelled, instanceIDService, true, "", "my-tmpl")
		require.ErrorIs(t, err, ErrTemplateNotManaged)
	})
}
