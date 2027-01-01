package gcs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/googleapi"
	raw "google.golang.org/api/storage/v1"

	argoErrors "github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

type tlsHandshakeTimeoutError struct{}

func (tlsHandshakeTimeoutError) Temporary() bool { return true }
func (tlsHandshakeTimeoutError) Error() string   { return "net/http: TLS handshake timeout" }

func TestIsTransientGCSErr(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	for _, test := range []struct {
		err         error
		shouldretry bool
	}{
		{&googleapi.Error{Code: 0}, false},
		{argoErrors.New(argoErrors.CodeNotFound, "no results for key: foo/bar"), false},
		{&googleapi.Error{Code: 429}, true},
		{&googleapi.Error{Code: 504}, true},
		{&googleapi.Error{Code: 518}, true},
		{&googleapi.Error{Code: 599}, true},
		{&url.Error{Op: "blah", URL: "blah", Err: errors.New("connection refused")}, true},
		{&url.Error{Op: "blah", URL: "blah", Err: errors.New("compute: Received 504 `Gateway Timeout\n`")}, true},
		{&url.Error{Op: "blah", URL: "blah", Err: errors.New("http2: client connection lost")}, true},
		{io.ErrUnexpectedEOF, true},
		{&tlsHandshakeTimeoutError{}, true},
		{fmt.Errorf("Test unwrapping of a temporary error: %w", &googleapi.Error{Code: 500}), true},
		{fmt.Errorf("Test unwrapping of a non-retriable error: %w", &googleapi.Error{Code: 400}), false},
		{fmt.Errorf("writer close: Post \"https://storage.googleapis.com/upload/storage/v1/b/bucket/o?alt=json&name=test.json&uploadType=multipart\": compute: Received 504 `Gateway Timeout\n`"), true},
		{fmt.Errorf("http2: client connection lost"), true},
	} {
		got := isTransientGCSErr(ctx, test.err)
		if got != test.shouldretry {
			t.Errorf("%+v: got %v, want %v", test, got, test.shouldretry)
		}
	}
}

func TestNormalizeGCSKey(t *testing.T) {
	// GCS object names always use "/"; normalizeGCSKey only converts "\" to "/" on
	// Windows, since "\" is a valid filename character on other OSes.
	for _, test := range []struct {
		key      string
		expected string
	}{
		{"utils\\p4", "utils/p4"},
		{"some\\prefix\\some-file.exe", "some/prefix/some-file.exe"},
		{"some/prefix/some-file.exe", "some/prefix/some-file.exe"},
		{"no-separators", "no-separators"},
	} {
		expected := test.expected
		if runtime.GOOS != "windows" {
			expected = test.key
		}
		got := normalizeGCSKey(test.key)
		if got != expected {
			t.Errorf("normalizeGCSKey(%q): got %q, want %q", test.key, got, expected)
		}
	}
}

const testBucket = "my-bucket"

// fakeGCS is an in-memory GCS server that supports uploading, listing and deleting objects.
type fakeGCS struct {
	mu        sync.Mutex
	names     []string
	listCalls int
	// denyDelete is the name of an object that cannot be deleted
	denyDelete string
	// denyList denies listing objects
	denyList bool
}

func (f *fakeGCS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	const objectsPath = "/b/" + testBucket + "/o"
	_, name, _ := strings.Cut(r.URL.Path, objectsPath)
	name = strings.TrimPrefix(name, "/")
	switch r.Method {
	case http.MethodPost:
		_, _ = io.Copy(io.Discard, r.Body)
		name = r.URL.Query().Get("name")
		f.names = append(f.names, name)
		slices.Sort(f.names)
		_ = json.NewEncoder(w).Encode(raw.Object{Bucket: testBucket, Name: name})
	case http.MethodDelete:
		if f.denyDelete != "" && name == f.denyDelete {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if !slices.Contains(f.names, name) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.names = slices.DeleteFunc(f.names, func(n string) bool { return n == name })
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet:
		f.listCalls++
		if f.denyList {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		// a small page size, so that listing a directory needs more than one request
		const pageSize = 2
		query := r.URL.Query()
		result := raw.Objects{}
		for _, n := range f.names {
			if !strings.HasPrefix(n, query.Get("prefix")) || n <= query.Get("pageToken") {
				continue
			}
			if len(result.Items) == pageSize {
				result.NextPageToken = result.Items[pageSize-1].Name
				break
			}
			result.Items = append(result.Items, &raw.Object{Bucket: testBucket, Name: n})
		}
		_ = json.NewEncoder(w).Encode(result)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func newFakeGCS(t *testing.T, names ...string) *fakeGCS {
	t.Helper()
	slices.Sort(names)
	fake := &fakeGCS{names: names}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	t.Setenv("STORAGE_EMULATOR_HOST", server.URL)
	return fake
}

func gcsArtifact(key string) *wfv1.Artifact {
	return &wfv1.Artifact{ArtifactLocation: wfv1.ArtifactLocation{
		GCS: &wfv1.GCSArtifact{GCSBucket: wfv1.GCSBucket{Bucket: testBucket}, Key: key},
	}}
}

func TestDelete(t *testing.T) {
	// objects whose names start like the directory's, but aren't in it
	others := []string{"wf/dir-2/a.txt", "wf/dir.log", "wf/other.txt"}

	for name, key := range map[string]string{
		"Directory":                  "wf/dir",
		"DirectoryWithTrailingSlash": "wf/dir/",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			fake := newFakeGCS(t, slices.Clone(others)...)
			dir := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0o700))
			for _, file := range []string{"a.txt", "b.txt", "sub/c.txt"} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte("content"), 0o600))
			}
			driver := &ArtifactDriver{}
			require.NoError(t, driver.Save(ctx, dir, gcsArtifact(key)))
			require.Subset(t, fake.names, []string{"wf/dir/a.txt", "wf/dir/b.txt", "wf/dir/sub/c.txt"})

			require.NoError(t, driver.Delete(ctx, gcsArtifact(key)))
			assert.Equal(t, others, fake.names)
		})
	}

	t.Run("DirectoryWithFolderObjects", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		// the Google Cloud console creates an object like "wf/dir/" for an empty folder
		fake := newFakeGCS(t, "wf/dir/", "wf/dir/a.txt", "wf/dir/sub/", "wf/dir/sub/c.txt")

		require.NoError(t, (&ArtifactDriver{}).Delete(ctx, gcsArtifact("wf/dir/")))
		assert.Empty(t, fake.names)
	})

	t.Run("File", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		fake := newFakeGCS(t, "wf/file.txt", "wf/file.txt.bak", "wf/file.txt/a.txt")

		require.NoError(t, (&ArtifactDriver{}).Delete(ctx, gcsArtifact("wf/file.txt")))
		assert.Equal(t, []string{"wf/file.txt.bak", "wf/file.txt/a.txt"}, fake.names)
		assert.Zero(t, fake.listCalls, "deleting a file should not need to list objects")
	})

	t.Run("NotFound", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		fake := newFakeGCS(t, slices.Clone(others)...)

		err := (&ArtifactDriver{}).Delete(ctx, gcsArtifact("wf/dir"))
		require.ErrorIs(t, err, storage.ErrObjectNotExist)
		assert.Equal(t, others, fake.names)
	})

	t.Run("DirectoryDeleteDenied", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		fake := newFakeGCS(t, "wf/dir/a.txt", "wf/dir/b.txt")
		fake.denyDelete = "wf/dir/b.txt"

		err := (&ArtifactDriver{}).Delete(ctx, gcsArtifact("wf/dir"))
		require.ErrorContains(t, err, "delete wf/dir/b.txt")
		assert.Equal(t, []string{"wf/dir/b.txt"}, fake.names)
	})

	t.Run("DirectoryListDenied", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		fake := newFakeGCS(t, "wf/dir/a.txt")
		fake.denyList = true

		err := (&ArtifactDriver{}).Delete(ctx, gcsArtifact("wf/dir"))
		require.ErrorContains(t, err, "list objects under wf/dir/")
		assert.Equal(t, []string{"wf/dir/a.txt"}, fake.names)
	})
}
