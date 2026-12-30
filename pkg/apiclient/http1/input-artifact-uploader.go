package http1

import (
	"context"
	"fmt"
	"io"
	"net/url"
)

type InputArtifactUploader = Facade

func (h InputArtifactUploader) UploadInputArtifact(ctx context.Context, namespace, workflowTemplateName, artifactName, filename string, content io.Reader) (string, error) {
	path := "/upload-artifacts/" + url.PathEscape(namespace) + "/" + url.PathEscape(workflowTemplateName) + "/" + url.PathEscape(artifactName)
	out := &struct {
		Key string `json:"key"`
	}{}
	if err := h.PostFile(ctx, path, "file", filename, content, out); err != nil {
		return "", err
	}
	if out.Key == "" {
		return "", fmt.Errorf("the Argo Server returned no key for input artifact %q", artifactName)
	}
	return out.Key, nil
}
