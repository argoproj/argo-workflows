package convert

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

func TestArtifactRepositoryConfigMap(t *testing.T) {
	t.Run("ControllerConfigMap", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "workflow-controller-configmap", Namespace: "argo"},
			Data:       map[string]string{"artifactRepository": "archiveLogs: true\ns3:\n  bucket: my-bucket\n", "parallelism": "10"},
		}
		out, err := ArtifactRepositoryConfigMap(cm)
		require.NoError(t, err)
		require.Len(t, out, 2)
		assert.Equal(t, map[string]string{"parallelism": "10", "artifactRepositoryRef": "name: workflow-controller-configmap\n"}, out[0].(*corev1.ConfigMap).Data)
		assert.Contains(t, cm.Data, "artifactRepository", "the input config map is not modified")
		repo := out[1].(*wfv1.WorkflowArtifactRepository)
		assert.Equal(t, "WorkflowArtifactRepository", repo.Kind)
		assert.Equal(t, "argoproj.io/v1alpha1", repo.APIVersion)
		assert.Equal(t, "workflow-controller-configmap", repo.Name, "named after the config map so that controllers sharing a namespace do not collide")
		assert.Equal(t, "argo", repo.Namespace)
		assert.True(t, *repo.Spec.ArchiveLogs)
		assert.Equal(t, "my-bucket", repo.Spec.S3.Bucket)
	})
	t.Run("ControllerConfigMapKeepsExistingRef", func(t *testing.T) {
		for _, tt := range []struct{ data, want map[string]string }{
			{
				data: map[string]string{"artifactRepository": "s3:\n  bucket: old\n", "artifactRepositoryRef": "name: in-use\n"},
				want: map[string]string{"artifactRepositoryRef": "name: in-use\n"},
			},
			{
				data: map[string]string{"config": "artifactRepository:\n  s3:\n    bucket: old\nartifactRepositoryRef:\n  name: in-use\n"},
				want: map[string]string{"config": "artifactRepositoryRef:\n  name: in-use\n"},
			},
		} {
			out, err := ArtifactRepositoryConfigMap(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "workflow-controller-configmap"}, Data: tt.data})
			require.NoError(t, err)
			require.Len(t, out, 2)
			assert.Equal(t, tt.want, out[0].(*corev1.ConfigMap).Data)
			assert.Equal(t, "old", out[1].(*wfv1.WorkflowArtifactRepository).Spec.S3.Bucket)
		}
	})
	t.Run("ConfigKeyNotAMap", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "other-app", Namespace: "argo"},
			Data:       map[string]string{"config": "[section]\nkey = value\n"},
		}
		out, err := ArtifactRepositoryConfigMap(cm)
		require.NoError(t, err)
		assert.Equal(t, []any{cm}, out)
	})
	t.Run("ArtifactRepositoriesConfigMap", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "my-repos",
				Namespace:   "my-ns",
				Annotations: map[string]string{"workflows.argoproj.io/default-artifact-repository": "b"},
			},
			Data: map[string]string{"b": "s3:\n  bucket: b\n", "a": "gcs:\n  bucket: a\n"},
		}
		out, err := ArtifactRepositoryConfigMap(cm)
		require.NoError(t, err)
		var names []string
		for _, o := range out {
			repo := o.(*wfv1.WorkflowArtifactRepository)
			assert.Equal(t, "my-ns", repo.Namespace)
			names = append(names, repo.Name)
		}
		assert.Equal(t, []string{"a", "b", "default"}, names)
		assert.Equal(t, "a", out[0].(*wfv1.WorkflowArtifactRepository).Spec.GCS.Bucket)
		assert.Equal(t, "b", out[2].(*wfv1.WorkflowArtifactRepository).Spec.S3.Bucket)
	})
	t.Run("ArtifactRepositoriesConfigMapWithoutAnnotation", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "artifact-repositories"},
			Data:       map[string]string{"a": "s3:\n  bucket: a\n"},
		}
		out, err := ArtifactRepositoryConfigMap(cm)
		require.NoError(t, err)
		require.Len(t, out, 1)
		assert.Equal(t, "a", out[0].(*wfv1.WorkflowArtifactRepository).Name)
	})
	t.Run("DefaultKeyMissing", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "artifact-repositories",
				Annotations: map[string]string{"workflows.argoproj.io/default-artifact-repository": "missing"},
			},
			Data: map[string]string{"a": "s3:\n  bucket: a\n"},
		}
		_, err := ArtifactRepositoryConfigMap(cm)
		require.ErrorContains(t, err, `default artifact repository "missing" is not a key`)
	})
	t.Run("OtherConfigMap", func(t *testing.T) {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "other"}, Data: map[string]string{"a": "b"}}
		out, err := ArtifactRepositoryConfigMap(cm)
		require.NoError(t, err)
		assert.Equal(t, []any{cm}, out)
	})
	t.Run("ControllerConfigMapConfigKey", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "workflow-controller-configmap", Namespace: "argo"},
			Data:       map[string]string{"config": "parallelism: 10\nartifactRepository:\n  archiveLogs: true\n  s3:\n    bucket: my-bucket\n"},
		}
		out, err := ArtifactRepositoryConfigMap(cm)
		require.NoError(t, err)
		require.Len(t, out, 2)
		assert.Equal(t, map[string]string{"config": "artifactRepositoryRef:\n  name: workflow-controller-configmap\nparallelism: 10\n"}, out[0].(*corev1.ConfigMap).Data)
		assert.Contains(t, cm.Data["config"], "artifactRepository", "the input config map is not modified")
		repo := out[1].(*wfv1.WorkflowArtifactRepository)
		assert.Equal(t, "workflow-controller-configmap", repo.Name)
		assert.Equal(t, "argo", repo.Namespace)
		assert.True(t, *repo.Spec.ArchiveLogs)
		assert.Equal(t, "my-bucket", repo.Spec.S3.Bucket)
	})
	t.Run("ControllerConfigMapConfigKeyOnlyRepository", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "workflow-controller-configmap"},
			Data:       map[string]string{"config": "artifactRepository:\n  s3:\n    bucket: my-bucket\n"},
		}
		out, err := ArtifactRepositoryConfigMap(cm)
		require.NoError(t, err)
		require.Len(t, out, 2)
		assert.Equal(t, map[string]string{"config": "artifactRepositoryRef:\n  name: workflow-controller-configmap\n"}, out[0].(*corev1.ConfigMap).Data)
	})
	t.Run("ControllerConfigMapConfigKeyWithoutRepository", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "workflow-controller-configmap"},
			Data:       map[string]string{"config": "parallelism: 10\n"},
		}
		out, err := ArtifactRepositoryConfigMap(cm)
		require.NoError(t, err)
		assert.Equal(t, []any{cm}, out)
	})
	t.Run("DefaultKeyIsDefault", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "artifact-repositories",
				Annotations: map[string]string{"workflows.argoproj.io/default-artifact-repository": "default"},
			},
			Data: map[string]string{"default": "s3:\n  bucket: a\n", "other": "s3:\n  bucket: b\n"},
		}
		out, err := ArtifactRepositoryConfigMap(cm)
		require.NoError(t, err)
		var names []string
		for _, o := range out {
			names = append(names, o.(*wfv1.WorkflowArtifactRepository).Name)
		}
		assert.Equal(t, []string{"default", "other"}, names, "one copy is enough")
	})
	t.Run("KeyNamedDefaultIsNotTheDefault", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "artifact-repositories",
				Annotations: map[string]string{"workflows.argoproj.io/default-artifact-repository": "b"},
			},
			Data: map[string]string{"b": "s3:\n  bucket: b\n", "default": "s3:\n  bucket: d\n"},
		}
		_, err := ArtifactRepositoryConfigMap(cm)
		require.ErrorContains(t, err, `has a key named "default" that is not its default artifact repository`)
	})
	t.Run("KeyNamedDefaultWithoutAnnotation", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "artifact-repositories"},
			Data:       map[string]string{"default": "s3:\n  bucket: d\n"},
		}
		_, err := ArtifactRepositoryConfigMap(cm)
		require.ErrorContains(t, err, `has a key named "default"`)
	})
	t.Run("InvalidResourceName", func(t *testing.T) {
		for _, key := range []string{"My_Repo", "my_repo", "-a"} {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "artifact-repositories"},
				Data:       map[string]string{key: "s3:\n  bucket: a\n"},
			}
			_, err := ArtifactRepositoryConfigMap(cm)
			require.ErrorContains(t, err, `is not a valid resource name`, key)
		}
	})
	t.Run("Invalid", func(t *testing.T) {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "artifact-repositories"}, Data: map[string]string{"a": "nope: true"}}
		_, err := ArtifactRepositoryConfigMap(cm)
		require.Error(t, err)
	})
}

func TestRepositoryNames(t *testing.T) {
	names := RepositoryNames{}
	repo := func(namespace, name string) *wfv1.WorkflowArtifactRepository {
		return &wfv1.WorkflowArtifactRepository{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	}
	require.NoError(t, names.Add(repo("argo", "default")))
	require.NoError(t, names.Add(repo("other", "default")), "the same name in another namespace is not a clash")
	require.ErrorContains(t, names.Add(repo("argo", "default")), `WorkflowArtifactRepository "default" in namespace "argo"`)
}

func TestArtifactRepositoryRef(t *testing.T) {
	for name, tt := range map[string]struct {
		in, want *wfv1.ArtifactRepositoryRef
		problem  string
	}{
		"Nil":                        {nil, nil, ""},
		"Empty":                      {&wfv1.ArtifactRepositoryRef{}, &wfv1.ArtifactRepositoryRef{}, ""},
		"Name":                       {&wfv1.ArtifactRepositoryRef{Name: "my-repo"}, &wfv1.ArtifactRepositoryRef{Name: "my-repo"}, ""},
		"Key":                        {&wfv1.ArtifactRepositoryRef{Key: "my-key"}, &wfv1.ArtifactRepositoryRef{Name: "my-key"}, ""},
		"DefaultConfigMapAndKey":     {&wfv1.ArtifactRepositoryRef{ConfigMap: "artifact-repositories", Key: "my-key"}, &wfv1.ArtifactRepositoryRef{Name: "my-key"}, ""},
		"OtherConfigMap":             {&wfv1.ArtifactRepositoryRef{ConfigMap: "my-cm", Key: "my-key"}, &wfv1.ArtifactRepositoryRef{ConfigMap: "my-cm", Key: "my-key"}, `config map "my-cm", which is only converted if it has the workflows.argoproj.io/default-artifact-repository annotation`},
		"ConfigMapWithoutKey":        {&wfv1.ArtifactRepositoryRef{ConfigMap: "my-cm"}, &wfv1.ArtifactRepositoryRef{ConfigMap: "my-cm"}, `config map "my-cm"`},
		"DefaultConfigMapWithoutKey": {&wfv1.ArtifactRepositoryRef{ConfigMap: "artifact-repositories"}, &wfv1.ArtifactRepositoryRef{ConfigMap: "artifact-repositories"}, "no key"},
		"KeyNotAResourceName":        {&wfv1.ArtifactRepositoryRef{Key: "My_Key"}, &wfv1.ArtifactRepositoryRef{Key: "My_Key"}, `"My_Key" is not a valid resource name`},
	} {
		t.Run(name, func(t *testing.T) {
			got, problem := ArtifactRepositoryRef(tt.in)
			assert.Equal(t, tt.want, got)
			if tt.problem == "" {
				assert.Empty(t, problem)
			} else {
				assert.Contains(t, problem, tt.problem)
			}
			lws := &LegacyWorkflowSpec{WorkflowSpec: wfv1.WorkflowSpec{ArtifactRepositoryRef: tt.in}}
			assert.Equal(t, tt.want, lws.ToCurrent().ArtifactRepositoryRef)
		})
	}
}
