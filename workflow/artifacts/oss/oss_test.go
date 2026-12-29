package oss

import (
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestIsTransientOSSErr(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	for _, errCode := range ossTransientErrorCodes {
		err := oss.ServiceError{Code: errCode}
		assert.True(t, isTransientOSSErr(ctx, err))
	}

	err := oss.ServiceError{Code: "NonTransientErrorCode"}
	assert.False(t, isTransientOSSErr(ctx, err))

	nonOSSErr := errors.New("Non-OSS error")
	assert.False(t, isTransientOSSErr(ctx, nonOSSErr))

	assert.False(t, isTransientOSSErr(ctx, nil))
}

const testBucket = "my-bucket"

// fakeOSS is an in-memory OSS server that supports putting, deleting and listing objects.
type fakeOSS struct {
	mu        sync.Mutex
	keys      []string
	listCalls int
	// failDelete is a key whose deletion is denied
	failDelete string
	// denyList denies listing objects
	denyList bool
}

func (f *fakeOSS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/"+testBucket+"/")
	switch r.Method {
	case http.MethodPut:
		if !slices.Contains(f.keys, key) {
			f.keys = append(f.keys, key)
			slices.Sort(f.keys)
		}
	case http.MethodDelete:
		if f.failDelete != "" && key == f.failDelete {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("<Error><Code>AccessDenied</Code></Error>"))
			return
		}
		// like OSS, succeed even if there is no object at the key
		f.keys = slices.DeleteFunc(f.keys, func(k string) bool { return k == key })
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet:
		f.listCalls++
		if f.denyList {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("<Error><Code>AccessDenied</Code></Error>"))
			return
		}
		// a small page size, so that listing a directory needs more than one request
		const pageSize = 2
		query := r.URL.Query()
		result := oss.ListObjectsResult{}
		for _, k := range f.keys {
			if !strings.HasPrefix(k, query.Get("prefix")) || k <= query.Get("marker") {
				continue
			}
			if len(result.Objects) == pageSize {
				result.IsTruncated = true
				result.NextMarker = result.Objects[pageSize-1].Key
				break
			}
			result.Objects = append(result.Objects, oss.ObjectProperties{Key: k})
		}
		_ = xml.NewEncoder(w).Encode(result)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func newFakeOSS(t *testing.T, keys ...string) (*fakeOSS, *ArtifactDriver) {
	t.Helper()
	slices.Sort(keys)
	fake := &fakeOSS{keys: keys}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	return fake, &ArtifactDriver{Endpoint: server.URL, AccessKey: "access", SecretKey: "secret"}
}

func ossArtifact(key string) *wfv1.Artifact {
	return &wfv1.Artifact{ArtifactLocation: wfv1.ArtifactLocation{
		OSS: &wfv1.OSSArtifact{OSSBucket: wfv1.OSSBucket{Bucket: testBucket}, Key: key},
	}}
}

func TestDelete(t *testing.T) {
	t.Run("Directory", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		// objects which share a prefix with the directory, but aren't in it
		others := []string{"wf/dir", "wf/dir-2/a.txt", "wf/other.txt"}
		fake, driver := newFakeOSS(t, slices.Clone(others)...)

		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub", "empty"), 0o700))
		for _, name := range []string{"a.txt", "b.txt", "sub/c.txt"} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("content"), 0o600))
		}
		artifact := ossArtifact("wf/dir/")
		require.NoError(t, driver.Save(ctx, dir, artifact))
		for _, key := range []string{"wf/dir/", "wf/dir/a.txt", "wf/dir/b.txt", "wf/dir/sub/", "wf/dir/sub/c.txt", "wf/dir/sub/empty/"} {
			require.Contains(t, fake.keys, key)
		}

		require.NoError(t, driver.Delete(ctx, artifact))
		assert.Equal(t, others, fake.keys)
	})

	t.Run("File", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		fake, driver := newFakeOSS(t, "wf/file.txt", "wf/file.txt.bak")

		require.NoError(t, driver.Delete(ctx, ossArtifact("wf/file.txt")))
		assert.Equal(t, []string{"wf/file.txt.bak"}, fake.keys)
		assert.Zero(t, fake.listCalls, "deleting a file should not need to list objects")
	})

	t.Run("DirectoryDeleteError", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		fake, driver := newFakeOSS(t, "wf/dir/", "wf/dir/a.txt")
		fake.failDelete = "wf/dir/a.txt"

		err := driver.Delete(ctx, ossArtifact("wf/dir/"))
		require.Error(t, err)
		assert.True(t, IsOssErrCode(err, "AccessDenied"))
		assert.Contains(t, fake.keys, "wf/dir/a.txt")
	})

	t.Run("DirectoryListDenied", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		keys := []string{"wf/dir/", "wf/dir/a.txt"}
		fake, driver := newFakeOSS(t, slices.Clone(keys)...)
		fake.denyList = true

		err := driver.Delete(ctx, ossArtifact("wf/dir/"))
		require.Error(t, err)
		assert.True(t, IsOssErrCode(err, "AccessDenied"))
		assert.Equal(t, keys, fake.keys)
	})
}
