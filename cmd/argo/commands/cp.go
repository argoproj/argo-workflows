package commands

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/argoproj/argo-workflows/v4/cmd/argo/commands/client"
	"github.com/argoproj/argo-workflows/v4/pkg/apiclient"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	tlsutil "github.com/argoproj/argo-workflows/v4/util/tls"
	wfutil "github.com/argoproj/argo-workflows/v4/workflow/util"
)

func NewCpCommand() *cobra.Command {
	var (
		namespace    string // --namespace
		nodeID       string // --node-id
		templateName string // --template-name
		artifactName string // --artifact-name
		customPath   string // --path
	)
	command := &cobra.Command{
		Use:   "cp my-wf output-directory ...",
		Short: "copy artifacts from workflow",
		Example: `# Copy a workflow's artifacts to a local output directory:

  argo cp my-wf output-directory

# Copy artifacts from a specific node in a workflow to a local output directory:

  argo cp my-wf output-directory --node-id=my-wf-node-id-123
`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 2 {
				cmd.HelpFunc()(cmd, args)
				return fmt.Errorf("incorrect number of arguments")
			}
			workflowName := args[0]
			outputDir := args[1]

			ctx := cmd.Context()
			ctx, apiClient, err := client.NewAPIClient(ctx)
			if err != nil {
				return err
			}
			serviceClient := apiClient.NewWorkflowServiceClient(ctx)
			if len(namespace) == 0 {
				namespace = client.Namespace(ctx)
			}
			workflow, err := serviceClient.GetWorkflow(ctx, &workflowpkg.WorkflowGetRequest{
				Name:      workflowName,
				Namespace: namespace,
			})
			if err != nil {
				return fmt.Errorf("failed to get workflow: %w", err)
			}

			workflowName = workflow.Name
			artifactSearchQuery := v1alpha1.ArtifactSearchQuery{
				ArtifactName: artifactName,
				TemplateName: templateName,
				NodeId:       nodeID,
			}
			artifactSearchResults := workflow.SearchArtifacts(&artifactSearchQuery)

			c, err := newArtifactHTTPClient(client.ArgoServerOpts)
			if err != nil {
				return err
			}

			// Every write goes through root, so neither workflow-controlled
			// names nor symlinks inside outputDir can place a file outside it.
			// root opens on the first artifact, so no match creates nothing.
			var root *os.Root
			defer func() {
				if root != nil {
					root.Close()
				}
			}()

			for _, artifact := range artifactSearchResults {
				nodeInfo := workflow.Status.Nodes.Find(func(n v1alpha1.NodeStatus) bool { return n.ID == artifact.NodeID })
				if nodeInfo == nil {
					return fmt.Errorf("could not get node status for node ID %s", artifact.NodeID)
				}
				outputPath, err := artifactOutputPath(customPath, []cpPathVariable{
					{"templateName", wfutil.GetTemplateFromNode(*nodeInfo)},
					{"namespace", namespace},
					{"workflowName", workflowName},
					{"nodeId", artifact.NodeID},
					{"artifactName", artifact.Name},
				})
				if err != nil {
					return fmt.Errorf("artifact %q of node %q: %w", artifact.Name, artifact.NodeID, err)
				}
				key, err := artifact.GetKey()
				if err != nil {
					return fmt.Errorf("error getting key for artifact: %w", err)
				}
				fileName := path.Base(key)
				if err = checkPathElement("file name", fileName); err != nil {
					return fmt.Errorf("artifact %q of node %q: %w", artifact.Name, artifact.NodeID, err)
				}
				if root == nil {
					if err = os.MkdirAll(outputDir, os.ModePerm); err != nil {
						return fmt.Errorf("failed to create output directory: %w", err)
					}
					if root, err = os.OpenRoot(outputDir); err != nil {
						return fmt.Errorf("failed to open output directory: %w", err)
					}
				}
				err = root.MkdirAll(outputPath, os.ModePerm)
				if err != nil {
					return fmt.Errorf("failed to create folder path: %w", err)
				}
				err = getAndStoreArtifactData(ctx, namespace, workflowName, artifact.NodeID, artifact.Name, fileName, root, outputPath, c, client.ArgoServerOpts)
				if err != nil {
					return fmt.Errorf("failed to get and store artifact data: %w", err)
				}
			}
			return nil
		},
	}
	command.Flags().StringVarP(&namespace, "namespace", "n", "", "namespace of workflow")
	command.Flags().StringVar(&nodeID, "node-id", "", "id of node in workflow")
	command.Flags().StringVar(&templateName, "template-name", "", "name of template in workflow")
	command.Flags().StringVar(&artifactName, "artifact-name", "", "name of output artifact in workflow")
	command.Flags().StringVar(&customPath, "path", "{namespace}/{workflowName}/{nodeId}/outputs/{artifactName}", "path inside the output directory to store each artifact in; use variables {workflowName}, {nodeId}, {templateName}, {artifactName}, and {namespace}; each variable must expand to a single path element, and a path that leaves the output directory is an error; example: {workflowName}/{templateName}/{artifactName}")
	return command
}

// cpPathVariable is one --path placeholder, without braces, and its value.
type cpPathVariable struct {
	name, value string
}

// artifactOutputPath substitutes vars into the --path template and returns
// the result relative to the output directory. Values come from the workflow,
// so each must be a single path element, and the result must stay local.
func artifactOutputPath(customPath string, vars []cpPathVariable) (string, error) {
	// Joining with "." keeps the old behavior of treating an absolute --path
	// as relative to the output directory.
	outputPath := filepath.Join(".", customPath)
	oldNew := make([]string, 0, 2*len(vars))
	for _, v := range vars {
		placeholder := "{" + v.name + "}"
		if !strings.Contains(outputPath, placeholder) {
			continue
		}
		// An empty value (for example the template name of an inline
		// template) collapses to nothing, as before.
		if v.value != "" {
			if err := checkPathElement(v.name, v.value); err != nil {
				return "", err
			}
		}
		oldNew = append(oldNew, placeholder, v.value)
	}
	// One pass, so a value containing a placeholder stays literal.
	outputPath = strings.NewReplacer(oldNew...).Replace(outputPath)
	// An empty value can leave a leading separator, which the old
	// filepath.Join with the output directory absorbed.
	outputPath = filepath.Join(".", outputPath)
	if !filepath.IsLocal(outputPath) {
		return "", fmt.Errorf("--path %q must stay inside the output directory", customPath)
	}
	return outputPath, nil
}

// checkPathElement rejects values that would not name exactly one file or
// directory inside their parent. A backslash is a separator only on Windows,
// so elsewhere it stays an ordinary file name character.
func checkPathElement(name, value string) error {
	if value == "." || filepath.Base(value) != value || !filepath.IsLocal(value) {
		return fmt.Errorf("unsafe %s %q in local path", name, value)
	}
	return nil
}

func newArtifactHTTPClient(opts apiclient.ArgoServerOpts) (*http.Client, error) {
	tlsConfig, err := tlsutil.GetClientTLSConfig(opts.ClientCert, opts.ClientKey, opts.CACert, opts.InsecureSkipVerify)
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig}}, nil
}

func getAndStoreArtifactData(ctx context.Context, namespace string, workflowName string, nodeID string, artifactName string, fileName string, root *os.Root, customPath string, c *http.Client, argoServerOpts apiclient.ArgoServerOpts) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/artifacts/%s/%s/%s/%s", argoServerOpts.GetURL(),
		url.PathEscape(namespace), url.PathEscape(workflowName), url.PathEscape(nodeID), url.PathEscape(artifactName)), nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	authString, err := client.GetAuthString(ctx)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", authString)
	resp, err := c.Do(request)
	if err != nil {
		return fmt.Errorf("request failed with: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &client.HTTPStatusError{StatusCode: resp.StatusCode, Status: resp.Status}
	}
	artifactFilePath := filepath.Join(customPath, fileName)
	fileWriter, err := root.Create(artifactFilePath)
	if err != nil {
		return fmt.Errorf("creating file failed: %w", err)
	}
	defer fileWriter.Close()
	_, err = io.Copy(fileWriter, resp.Body)
	if err != nil {
		return fmt.Errorf("copying file contents failed: %w", err)
	}
	log.Printf("Created %q", fileName)
	return nil
}
