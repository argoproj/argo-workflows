package azure

import (
	"encoding/xml"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

const testContainer = "my-container"

type listedBlob struct {
	Name string
}

type listBlobsResponse struct {
	XMLName xml.Name     `xml:"EnumerationResults"`
	Blobs   []listedBlob `xml:"Blobs>Blob"`
}

// fakeAzure is an in-memory Azure Blob Storage server that supports listing, downloading and
// deleting blobs. It maps blob names to their content.
type fakeAzure struct {
	mu    sync.Mutex
	blobs map[string]string
}

func (f *fakeAzure) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Query().Get("comp") == "list" {
		resp := listBlobsResponse{}
		for _, name := range f.names() {
			if strings.HasPrefix(name, r.URL.Query().Get("prefix")) {
				resp.Blobs = append(resp.Blobs, listedBlob{Name: name})
			}
		}
		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(resp)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/"+testContainer+"/")
	content, ok := f.blobs[name]
	if !ok {
		w.Header().Set("x-ms-error-code", "BlobNotFound")
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		w.Header().Set("ETag", `"etag"`)
		if v := r.Header.Get("x-ms-range"); v != "" {
			r.Header.Set("Range", v)
		}
		http.ServeContent(w, r, name, time.Time{}, strings.NewReader(content))
	case http.MethodDelete:
		delete(f.blobs, name)
		w.WriteHeader(http.StatusAccepted)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeAzure) names() []string {
	return slices.Sorted(maps.Keys(f.blobs))
}

func newFakeAzure(t *testing.T, names ...string) (*fakeAzure, *ArtifactDriver) {
	t.Helper()
	fake := &fakeAzure{blobs: map[string]string{}}
	for _, name := range names {
		fake.blobs[name] = "content of " + name
	}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	// a SAS token, as a shared key would need the account name in the URL
	return fake, &ArtifactDriver{Endpoint: server.URL, Container: testContainer, AccountKey: "sv=2020-01-01&sig=fake"}
}

func azureArtifact(blob string) *wfv1.Artifact {
	return &wfv1.Artifact{ArtifactLocation: wfv1.ArtifactLocation{Azure: &wfv1.AzureArtifact{Blob: blob}}}
}

func TestDelete(t *testing.T) {
	// blobs which share a prefix with the directory, but aren't in it
	others := []string{"wf/dir-2/a.txt", "wf/dir.log", "wf/other.txt"}

	for name, blob := range map[string]string{
		"Directory":                  "wf/dir",
		"DirectoryWithTrailingSlash": "wf/dir/",
	} {
		t.Run(name, func(t *testing.T) {
			fake, driver := newFakeAzure(t, append([]string{"wf/dir/a.txt", "wf/dir/sub/b.txt"}, others...)...)
			require.NoError(t, driver.Delete(logging.TestContext(t.Context()), azureArtifact(blob)))
			assert.Equal(t, others, fake.names())
		})
	}

	// ADLS Gen 2 accounts have a blob for the directory itself
	t.Run("DirectoryBlob", func(t *testing.T) {
		fake, driver := newFakeAzure(t, append([]string{"wf/dir", "wf/dir/a.txt"}, others...)...)
		require.NoError(t, driver.Delete(logging.TestContext(t.Context()), azureArtifact("wf/dir")))
		assert.Equal(t, others, fake.names())
	})

	t.Run("File", func(t *testing.T) {
		fake, driver := newFakeAzure(t, "wf/file.txt", "wf/file.txt.bak")
		require.NoError(t, driver.Delete(logging.TestContext(t.Context()), azureArtifact("wf/file.txt")))
		assert.Equal(t, []string{"wf/file.txt.bak"}, fake.names())
	})
}

func TestLoadDirectory(t *testing.T) {
	_, driver := newFakeAzure(t, "wf/dir/a.txt", "wf/dir/sub/b.txt", "wf/dir-2/a.txt", "wf/dir.log")
	dest := filepath.Join(t.TempDir(), "dest")
	require.NoError(t, driver.Load(logging.TestContext(t.Context()), azureArtifact("wf/dir"), dest))

	var files []string
	require.NoError(t, filepath.WalkDir(dest, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dest, path)
		files = append(files, filepath.ToSlash(rel))
		return err
	}))
	assert.Equal(t, []string{"a.txt", "sub/b.txt"}, files)
	content, err := os.ReadFile(filepath.Join(dest, "sub", "b.txt"))
	require.NoError(t, err)
	assert.Equal(t, "content of wf/dir/sub/b.txt", string(content))
}
