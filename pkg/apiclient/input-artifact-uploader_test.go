package apiclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestClient_NewInputArtifactUploader(t *testing.T) {
	type received struct {
		path, authorization, filename, content string
	}
	got := make(chan received, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		file, header, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer file.Close()
		content, err := io.ReadAll(file)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		got <- received{r.URL.Path, r.Header.Get("Authorization"), header.Filename, string(content)}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"my-artifact","key":"uploads/argo/1234/data.csv"}`))
	}))
	defer srv.Close()
	opts := ArgoServerOpts{URL: strings.TrimPrefix(srv.URL, "http://"), Path: "/argo"}

	transports := map[string]func(ctx context.Context) (Client, error){
		"HTTP1": func(ctx context.Context) (Client, error) {
			_, c, err := newHTTP1Client(ctx, opts, "Bearer my-token", nil)
			return c, err
		},
		"gRPC": func(ctx context.Context) (Client, error) {
			_, c, err := newArgoServerClient(ctx, opts, "Bearer my-token")
			return c, err
		},
	}
	for name, newClient := range transports {
		t.Run(name+" uploads to the Argo Server with the client's authorization", func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			c, err := newClient(ctx)
			require.NoError(t, err)

			uploader, err := c.NewInputArtifactUploader()
			require.NoError(t, err)
			key, err := uploader.UploadInputArtifact(ctx, "argo", "my-wftmpl", "my-artifact", "data.csv", strings.NewReader("a,b\n1,2\n"))

			require.NoError(t, err)
			assert.Equal(t, "uploads/argo/1234/data.csv", key)
			assert.Equal(t, received{"/argo/upload-artifacts/argo/my-wftmpl/my-artifact", "Bearer my-token", "data.csv", "a,b\n1,2\n"}, <-got)
		})
	}

	t.Run("kube client has no Argo Server to upload to", func(t *testing.T) {
		_, err := (&argoKubeClient{}).NewInputArtifactUploader()
		require.ErrorIs(t, err, ErrNoArgoServer)
	})

	t.Run("offline client has no Argo Server to upload to", func(t *testing.T) {
		_, err := (&offlineClient{}).NewInputArtifactUploader()
		require.ErrorIs(t, err, ErrNoArgoServer)
	})
}
