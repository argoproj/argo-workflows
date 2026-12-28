package entrypoint

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	pkgv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// TestLookup runs against an in-memory registry, so it needs no network.
func TestLookup(t *testing.T) {
	var requests atomic.Int32
	handler := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	repository := strings.TrimPrefix(server.URL, "http://") + "/test/image"

	// Publish the image for two platforms, with the current one last, so the test
	// fails if the lookup just takes the first. On linux/amd64, as in CI, it passes
	// even without remote.WithPlatform, because that is the library's default platform.
	index := mutate.AppendManifests(empty.Index,
		platformImage(t, "other-os", "other-arch", pkgv1.Config{Entrypoint: []string{"/other"}}),
		platformImage(t, runtime.GOOS, runtime.GOARCH, pkgv1.Config{Entrypoint: []string{"/entrypoint"}, Cmd: []string{"arg"}}),
	)
	ref, err := name.ParseReference(repository + ":v1")
	require.NoError(t, err)
	require.NoError(t, remote.WriteIndex(ref, index))

	newLookup := func(images map[string]config.Image) Interface {
		return New(fake.NewClientset(), images)
	}

	t.Run("ConfiguredImageWins", func(t *testing.T) {
		image, err := newLookup(map[string]config.Image{
			repository + ":v1": {Entrypoint: []string{"/configured"}, Cmd: []string{"configured-arg"}},
		}).Lookup(logging.TestContext(t.Context()), repository+":v1", Options{})
		require.NoError(t, err)
		assert.Equal(t, &Image{Entrypoint: []string{"/configured"}, Cmd: []string{"configured-arg"}}, image)
	})
	t.Run("UnlistedImageIsReadFromRegistry", func(t *testing.T) {
		image, err := newLookup(nil).Lookup(logging.TestContext(t.Context()), repository+":v1", Options{})
		require.NoError(t, err)
		assert.Equal(t, &Image{Entrypoint: []string{"/entrypoint"}, Cmd: []string{"arg"}}, image)
	})
	t.Run("RegistryResultIsCached", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		lookup := newLookup(nil)
		first, err := lookup.Lookup(ctx, repository+":v1", Options{})
		require.NoError(t, err)
		before := requests.Load()
		second, err := lookup.Lookup(ctx, repository+":v1", Options{})
		require.NoError(t, err)
		assert.Equal(t, first, second)
		assert.Equal(t, before, requests.Load(), "the second lookup must not reach the registry")
	})
	t.Run("UnknownTag", func(t *testing.T) {
		_, err := newLookup(nil).Lookup(logging.TestContext(t.Context()), repository+":nope", Options{})
		require.Error(t, err)
		assert.NotEqual(t, "image not found", err.Error(), "the registry's error must be returned")
	})
}

func platformImage(t *testing.T, os, arch string, cfg pkgv1.Config) mutate.IndexAddendum {
	t.Helper()
	image, err := mutate.Config(empty.Image, cfg)
	require.NoError(t, err)
	return mutate.IndexAddendum{
		Add:        image,
		Descriptor: pkgv1.Descriptor{Platform: &pkgv1.Platform{OS: os, Architecture: arch}},
	}
}
