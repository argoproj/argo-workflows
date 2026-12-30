package convert

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	wf "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/artifactrepositories"
)

// RepositoryNames records the WorkflowArtifactRepositories that one run writes,
// because kubectl apply keeps only the last of two with the same namespace and name.
type RepositoryNames map[string]struct{}

// Add returns an error if a WorkflowArtifactRepository with the same namespace and name was already added.
func (n RepositoryNames) Add(repo *wfv1.WorkflowArtifactRepository) error {
	id := repo.Namespace + "/" + repo.Name
	if _, ok := n[id]; ok {
		return fmt.Errorf("more than one artifact repository would be written as WorkflowArtifactRepository %q in namespace %q", repo.Name, repo.Namespace)
	}
	n[id] = struct{}{}
	return nil
}

// ArtifactRepositoryConfigMap moves deprecated artifact repositories out of a config map into WorkflowArtifactRepositories.
// The artifactRepository key of a controller config map, or the artifactRepository field of its config key,
// becomes a WorkflowArtifactRepository named after the config map, which artifactRepositoryRef.name in the config then refers to
// unless it already names another one, because that one is the default in use.
// An artifact repository config map becomes one WorkflowArtifactRepository per key,
// and its default key is also written as one named default.
// Any other config map is returned unchanged.
func ArtifactRepositoryConfigMap(cm *corev1.ConfigMap) ([]any, error) {
	if data, ok := cm.Data["artifactRepository"]; ok {
		out := cm.DeepCopy()
		delete(out.Data, "artifactRepository")
		var ref map[string]any
		if err := yaml.Unmarshal([]byte(cm.Data["artifactRepositoryRef"]), &ref); err != nil {
			return nil, fmt.Errorf("failed to parse artifactRepositoryRef in config map %q: %w", cm.Name, err)
		}
		if name, _ := ref["name"].(string); name == "" {
			out.Data["artifactRepositoryRef"] = "name: " + cm.Name + "\n"
		}
		return controllerConfigMap(cm, out, data)
	}
	if config, ok := cm.Data["config"]; ok {
		// A config key that is not a YAML map, such as an INI file, belongs to some other application.
		var fields map[string]any
		if err := yaml.Unmarshal([]byte(config), &fields); err != nil {
			fields = nil
		}
		if value, found := fields["artifactRepository"]; found {
			data, err := yaml.Marshal(value)
			if err != nil {
				return nil, err
			}
			delete(fields, "artifactRepository")
			ref, _ := fields["artifactRepositoryRef"].(map[string]any)
			if name, _ := ref["name"].(string); name == "" {
				fields["artifactRepositoryRef"] = map[string]any{"name": cm.Name}
			}
			out := cm.DeepCopy()
			rest, err := yaml.Marshal(fields)
			if err != nil {
				return nil, err
			}
			out.Data["config"] = string(rest)
			return controllerConfigMap(cm, out, string(data))
		}
	}
	defaultKey, ok := cm.Annotations[artifactrepositories.DefaultKeyAnnotation]
	if !ok && cm.Name != artifactrepositories.ConfigMapName {
		return []any{cm}, nil
	}
	if _, found := cm.Data[defaultKey]; defaultKey != "" && !found {
		return nil, fmt.Errorf("default artifact repository %q is not a key of config map %q", defaultKey, cm.Name)
	}
	var out []any
	for _, key := range slices.Sorted(maps.Keys(cm.Data)) {
		if key == artifactrepositories.DefaultName && key != defaultKey {
			return nil, fmt.Errorf("config map %q has a key named %q that is not its default artifact repository, which would replace the default one", cm.Name, key)
		}
		names := []string{key}
		if key == defaultKey && key != artifactrepositories.DefaultName {
			names = append(names, artifactrepositories.DefaultName)
		}
		for _, name := range names {
			repo, err := newWorkflowArtifactRepository(cm.Namespace, name, cm.Data[key])
			if err != nil {
				return nil, err
			}
			out = append(out, repo)
		}
	}
	return out, nil
}

func controllerConfigMap(cm, without *corev1.ConfigMap, data string) ([]any, error) {
	repo, err := newWorkflowArtifactRepository(cm.Namespace, cm.Name, data)
	if err != nil {
		return nil, err
	}
	return []any{without, repo}, nil
}

func newWorkflowArtifactRepository(namespace, name, data string) (*wfv1.WorkflowArtifactRepository, error) {
	if msgs := validation.IsDNS1123Subdomain(name); len(msgs) > 0 {
		return nil, fmt.Errorf("artifact repository %q is not a valid resource name: %s", name, strings.Join(msgs, ", "))
	}
	repo := &wfv1.WorkflowArtifactRepository{
		TypeMeta:   metav1.TypeMeta{APIVersion: wfv1.SchemeGroupVersion.String(), Kind: wf.WorkflowArtifactRepositoryKind},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
	}
	if err := yaml.UnmarshalStrict([]byte(data), &repo.Spec); err != nil {
		return nil, fmt.Errorf("failed to parse artifact repository %q: %w", name, err)
	}
	return repo, nil
}

// ArtifactRepositoryRef returns the ref that replaces a deprecated artifactRepositoryRef key by the name of the
// WorkflowArtifactRepository that ArtifactRepositoryConfigMap writes for it.
// Only a ref to the artifact-repositories config map can be converted here, because the ref alone doesn't show whether another config map is annotated.
// Any other ref is returned unchanged, with the reason in problem.
func ArtifactRepositoryRef(ref *wfv1.ArtifactRepositoryRef) (converted *wfv1.ArtifactRepositoryRef, problem string) {
	switch {
	case ref == nil, ref.Name != "", ref.ConfigMap == "" && ref.Key == "":
		return ref, ""
	case ref.ConfigMap != "" && ref.ConfigMap != artifactrepositories.ConfigMapName:
		return ref, fmt.Sprintf("artifactRepositoryRef refers to config map %q, which is only converted if it has the %s annotation, so set name to the WorkflowArtifactRepository that conversion writes for the key", ref.ConfigMap, artifactrepositories.DefaultKeyAnnotation)
	case ref.Key == "":
		return ref, "artifactRepositoryRef has a configMap but no key, so set name to a WorkflowArtifactRepository"
	}
	if msgs := validation.IsDNS1123Subdomain(ref.Key); len(msgs) > 0 {
		return ref, fmt.Sprintf("artifactRepositoryRef key %q is not a valid resource name (%s), so set name to a WorkflowArtifactRepository", ref.Key, strings.Join(msgs, ", "))
	}
	return &wfv1.ArtifactRepositoryRef{Name: ref.Key}, ""
}
