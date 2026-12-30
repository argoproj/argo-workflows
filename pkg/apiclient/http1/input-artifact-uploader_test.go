package http1

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestFacade_UploadInputArtifact(t *testing.T) {
	t.Run("posts to the upload path with each segment escaped and returns the key", func(t *testing.T) {
		paths := make(chan string, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			paths <- r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"in?put #1","key":"uploads/my-ns/1234/data.csv"}`))
		}))
		defer srv.Close()
		f := Facade{baseURL: srv.URL}

		key, err := f.UploadInputArtifact(logging.TestContext(t.Context()), "my-ns", "my-wftmpl", "in?put #1", "data.csv", strings.NewReader("x"))

		require.NoError(t, err)
		assert.Equal(t, "uploads/my-ns/1234/data.csv", key)
		assert.Equal(t, "/upload-artifacts/my-ns/my-wftmpl/in?put #1", <-paths)
	})

	t.Run("rejects a response without a key", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"my-artifact"}`))
		}))
		defer srv.Close()
		f := Facade{baseURL: srv.URL}

		_, err := f.UploadInputArtifact(logging.TestContext(t.Context()), "argo", "my-wftmpl", "my-artifact", "data.csv", strings.NewReader("x"))

		require.ErrorContains(t, err, "no key")
	})
}
