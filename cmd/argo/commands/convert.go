package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-workflows/v4/cmd/argo/commands/common"
	wf "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fileutil "github.com/argoproj/argo-workflows/v4/util/file"
	jsonpkg "github.com/argoproj/argo-workflows/v4/util/json"
	"github.com/argoproj/argo-workflows/v4/workflow/convert"
)

func NewConvertCommand() *cobra.Command {
	var (
		output = common.EnumFlagValue{
			AllowedValues: []string{"yaml", "json"},
			Value:         "yaml",
		}
	)

	command := &cobra.Command{
		Use:   "convert FILE...",
		Short: "convert workflow manifests from legacy format to current format",
		Long:  "Converts singular schedule, mutex and semaphore fields to the new plural versions, and artifact repository config maps and artifactRepositoryRef keys to WorkflowArtifactRepositories, outputting to stdout",
		Example: `
# Convert manifests in a specified directory:

  argo convert ./manifests

# Convert a single file:

  argo convert workflow.yaml

# Convert from stdin:

  cat workflow.yaml | argo convert -

# Convert artifact repository config maps:

  kubectl get configmap workflow-controller-configmap artifact-repositories -n argo -o yaml | argo convert -`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConvert(cmd.Context(), args, output.String())
		},
	}

	command.Flags().VarP(&output, "output", "o", "Output format. "+output.Usage())
	command.Flags().BoolVar(&common.NoColor, "no-color", false, "Disable colorized output")

	return command
}

var yamlSeparator = regexp.MustCompile(`\n---`)

func runConvert(ctx context.Context, args []string, output string) error {
	// Nothing is written until every document has converted, so a failure cannot leave a partial result to be applied.
	var out bytes.Buffer
	names := convert.RepositoryNames{}
	for _, file := range args {
		err := fileutil.WalkManifests(ctx, file, func(path string, data []byte) error {
			if jsonpkg.IsJSON(data) {
				// Parse single JSON document
				if err := convertDocument(&out, data, output, true, names); err != nil {
					return fmt.Errorf("error converting %s: %w", path, err)
				}
			} else {
				// Split YAML documents
				for _, doc := range yamlSeparator.Split(string(data), -1) {
					doc = strings.TrimSpace(doc)
					if doc == "" {
						continue
					}
					if err := convertDocument(&out, []byte(doc), output, false, names); err != nil {
						return fmt.Errorf("error converting %s: %w", path, err)
					}
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	_, err := os.Stdout.Write(out.Bytes())
	return err
}

func convertDocument(w io.Writer, data []byte, outputFormat string, isJSON bool, names convert.RepositoryNames) error {
	// First, determine the kind
	var typeMeta metav1.TypeMeta
	if err := yaml.Unmarshal(data, &typeMeta); err != nil {
		return fmt.Errorf("failed to parse TypeMeta: %w", err)
	}

	var converted any

	// Parse into legacy type and convert to current type
	switch typeMeta.Kind {
	case wf.CronWorkflowKind:
		var legacy convert.LegacyCronWorkflow
		if err := yaml.Unmarshal(data, &legacy); err != nil {
			return fmt.Errorf("failed to parse CronWorkflow: %w", err)
		}
		warnArtifactRepositoryRef(legacy.Name, legacy.Spec.WorkflowSpec.ArtifactRepositoryRef)
		converted = legacy.ToCurrent()

	case wf.WorkflowKind:
		var legacy convert.LegacyWorkflow
		if err := yaml.Unmarshal(data, &legacy); err != nil {
			return fmt.Errorf("failed to parse Workflow: %w", err)
		}
		warnArtifactRepositoryRef(legacy.Name, legacy.Spec.ArtifactRepositoryRef)
		converted = legacy.ToCurrent()

	case wf.WorkflowTemplateKind:
		var legacy convert.LegacyWorkflowTemplate
		if err := yaml.Unmarshal(data, &legacy); err != nil {
			return fmt.Errorf("failed to parse WorkflowTemplate: %w", err)
		}
		warnArtifactRepositoryRef(legacy.Name, legacy.Spec.ArtifactRepositoryRef)
		converted = legacy.ToCurrent()

	case wf.ClusterWorkflowTemplateKind:
		var legacy convert.LegacyClusterWorkflowTemplate
		if err := yaml.Unmarshal(data, &legacy); err != nil {
			return fmt.Errorf("failed to parse ClusterWorkflowTemplate: %w", err)
		}
		warnArtifactRepositoryRef(legacy.Name, legacy.Spec.ArtifactRepositoryRef)
		converted = legacy.ToCurrent()

	case "List":
		// kubectl get returns a List when it is given more than one name
		var list struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := yaml.Unmarshal(data, &list); err != nil {
			return fmt.Errorf("failed to parse List: %w", err)
		}
		for _, item := range list.Items {
			if err := convertDocument(w, item, outputFormat, isJSON, names); err != nil {
				return err
			}
		}
		return nil

	case "ConfigMap":
		var cm corev1.ConfigMap
		if err := yaml.Unmarshal(data, &cm); err != nil {
			return fmt.Errorf("failed to parse ConfigMap: %w", err)
		}
		objs, err := convert.ArtifactRepositoryConfigMap(&cm)
		if err != nil {
			return err
		}
		for _, obj := range objs {
			if repo, ok := obj.(*wfv1.WorkflowArtifactRepository); ok {
				if err := names.Add(repo); err != nil {
					return err
				}
			}
			if err := outputObject(w, obj, outputFormat, isJSON); err != nil {
				return err
			}
		}
		return nil

	default:
		// Unknown type - pass through unchanged
		// Re-parse as generic map to preserve structure
		var generic map[string]any
		if err := yaml.Unmarshal(data, &generic); err != nil {
			return fmt.Errorf("failed to parse unknown kind %s: %w", typeMeta.Kind, err)
		}
		converted = generic
	}

	return outputObject(w, converted, outputFormat, isJSON)
}

func warnArtifactRepositoryRef(name string, ref *wfv1.ArtifactRepositoryRef) {
	if _, problem := convert.ArtifactRepositoryRef(ref); problem != "" {
		fmt.Fprintf(os.Stderr, "warning: %s: %s\n", name, problem)
	}
}

func outputObject(w io.Writer, obj any, format string, preferJSON bool) error {
	var outBytes []byte
	var err error

	// Output JSON if format is "json", or if input was JSON and format is not explicitly "yaml"
	// This preserves input format by default while allowing explicit format override
	outputJSON := format == "json" || (preferJSON && format != "yaml")

	if outputJSON {
		outBytes, err = json.Marshal(obj)
		if err != nil {
			return err
		}
		fmt.Fprintln(w, string(outBytes))
	} else {
		outBytes, err = yaml.Marshal(obj)
		if err != nil {
			return err
		}
		// Print separator between objects for YAML
		if _, err := w.Write([]byte("---\n")); err != nil {
			return err
		}
		if _, err := w.Write(outBytes); err != nil {
			return err
		}
	}

	return nil
}
