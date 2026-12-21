package http

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	argoerrors "github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestHTTPArtifactDriver_Load(t *testing.T) {
	driver := &ArtifactDriver{Client: http.DefaultClient}
	a := &wfv1.HTTPArtifact{
		URL: "https://github.com/argoproj/argo-workflows",
	}
	tempDir := t.TempDir()

	t.Run("Found", func(t *testing.T) {
		tempFile := filepath.Join(tempDir, "found")
		ctx := logging.TestContext(t.Context())
		err := driver.Load(ctx, &wfv1.Artifact{
			ArtifactLocation: wfv1.ArtifactLocation{HTTP: a},
		}, tempFile)
		require.NoError(t, err)
		_, err = os.Stat(tempFile)
		require.NoError(t, err)
	})
	t.Run("FoundWithRequestHeaders", func(t *testing.T) {
		tempFile := filepath.Join(tempDir, "found-with-request-headers")
		h1 := wfv1.Header{Name: "Accept", Value: "application/json"}
		h2 := wfv1.Header{Name: "Authorization", Value: "Bearer foo-bar"}
		a.Headers = []wfv1.Header{h1, h2}
		ctx := logging.TestContext(t.Context())
		err := driver.Load(ctx, &wfv1.Artifact{
			ArtifactLocation: wfv1.ArtifactLocation{HTTP: a},
		}, tempFile)
		require.NoError(t, err)
		_, err = os.Stat(tempFile)
		require.NoError(t, err)
		assert.FileExists(t, tempFile)
	})
	t.Run("NotFound", func(t *testing.T) {
		tempFile := filepath.Join(tempDir, "not-found")
		ctx := logging.TestContext(t.Context())
		err := driver.Load(ctx, &wfv1.Artifact{
			ArtifactLocation: wfv1.ArtifactLocation{
				HTTP: &wfv1.HTTPArtifact{URL: "https://github.com/argoproj/argo-workflows/not-found"},
			},
		}, tempFile)
		require.Error(t, err)
		var argoError argoerrors.ArgoError
		require.ErrorAs(t, err, &argoError)
		assert.Equal(t, argoerrors.CodeNotFound, argoError.Code())
	})
}

func TestArtifactoryArtifactDriver_Load(t *testing.T) {
	driver := &ArtifactDriver{Client: http.DefaultClient}
	tempDir := t.TempDir()

	t.Run("NotFound", func(t *testing.T) {
		tempFile := filepath.Join(tempDir, "not-found")
		ctx := logging.TestContext(t.Context())
		err := driver.Load(ctx, &wfv1.Artifact{
			ArtifactLocation: wfv1.ArtifactLocation{
				Artifactory: &wfv1.ArtifactoryArtifact{URL: "https://github.com/argoproj/argo-workflows/not-found"},
			},
		}, tempFile)
		require.Error(t, err)
		var argoError argoerrors.ArgoError
		require.ErrorAs(t, err, &argoError)
		assert.Equal(t, argoerrors.CodeNotFound, argoError.Code())
	})
	t.Run("Found", func(t *testing.T) {
		tempFile := filepath.Join(tempDir, "found")
		ctx := logging.TestContext(t.Context())
		err := driver.Load(ctx, &wfv1.Artifact{
			ArtifactLocation: wfv1.ArtifactLocation{
				Artifactory: &wfv1.ArtifactoryArtifact{URL: "https://github.com/argoproj/argo-workflows"},
			},
		}, tempFile)
		require.NoError(t, err)
		_, err = os.Stat(tempFile)
		require.NoError(t, err)
	})
}

func TestHTTPArtifactDriver_BearerToken(t *testing.T) {
	const token = "my-service-account-token"

	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("content"))
	}))
	defer svr.Close()

	driver := &ArtifactDriver{
		BearerToken: token,
		Client:      &http.Client{},
	}
	tempFile := filepath.Join(t.TempDir(), "out")
	ctx := logging.TestContext(t.Context())
	err := driver.Load(ctx, &wfv1.Artifact{
		ArtifactLocation: wfv1.ArtifactLocation{
			HTTP: &wfv1.HTTPArtifact{URL: svr.URL},
		},
	}, tempFile)
	require.NoError(t, err)
	assert.FileExists(t, tempFile)
}

// TestHTTPArtifactDriver_SaveBearerToken checks that Save sends the bearer token, and that it takes precedence over basic auth.
func TestHTTPArtifactDriver_SaveBearerToken(t *testing.T) {
	const token = "my-service-account-token"
	content := "artifact content"
	tempFile := filepath.Join(t.TempDir(), "in")
	require.NoError(t, os.WriteFile(tempFile, []byte(content), 0o600))

	tests := []struct {
		name     string
		username string
		password string
	}{
		{name: "bearer only"},
		{name: "bearer overrides basic auth", username: "user", password: "pass"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotAuth, gotBody string
			svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				gotBody = string(body)
				w.WriteHeader(http.StatusCreated)
			}))
			defer svr.Close()

			driver := &ArtifactDriver{
				Username:    tt.username,
				Password:    tt.password,
				BearerToken: token,
				Client:      svr.Client(),
			}
			ctx := logging.TestContext(t.Context())
			err := driver.Save(ctx, tempFile, &wfv1.Artifact{
				ArtifactLocation: wfv1.ArtifactLocation{
					HTTP: &wfv1.HTTPArtifact{URL: svr.URL},
				},
			})
			require.NoError(t, err)
			assert.Equal(t, "Bearer "+token, gotAuth)
			assert.Equal(t, content, gotBody)
		})
	}
}

// TestSaveContentLength checks that Save sends the file's size as Content-Length
// instead of a chunked body, including after a 307 redirect.
func TestSaveContentLength(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	tests := []struct {
		name        string
		content     string
		artifactory bool
		redirect    bool
	}{
		{name: "http", content: "hello"},
		{name: "artifactory", content: "hello", artifactory: true},
		{name: "empty file", content: ""},
		{name: "after a 307 redirect", content: "hello", redirect: true},
		{name: "empty file after a 307 redirect", content: "", redirect: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempFile := filepath.Join(t.TempDir(), "artifact")
			require.NoError(t, os.WriteFile(tempFile, []byte(tt.content), 0o600))

			var requests atomic.Int32
			svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, strconv.Itoa(len(tt.content)), r.Header.Get("Content-Length"))
				assert.Empty(t, r.TransferEncoding)
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, tt.content, string(body))
				if requests.Add(1) == 1 && tt.redirect {
					w.Header().Add("Location", r.RequestURI)
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				w.WriteHeader(http.StatusCreated)
			}))
			defer svr.Close()

			driver := &ArtifactDriver{Client: svr.Client()}
			art := &wfv1.Artifact{ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: svr.URL}}}
			if tt.artifactory {
				art.ArtifactLocation = wfv1.ArtifactLocation{Artifactory: &wfv1.ArtifactoryArtifact{URL: svr.URL}}
			}
			require.NoError(t, driver.Save(ctx, tempFile, art))
			wantRequests := int32(1)
			if tt.redirect {
				wantRequests = 2
			}
			assert.Equal(t, wantRequests, requests.Load())
		})
	}
}

func TestSaveStream(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	content := "streamed artifact content"

	t.Run("streams the reader body to an HTTP destination", func(t *testing.T) {
		var received string
		svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPut, r.Method)
			buf := new(bytes.Buffer)
			_, err := buf.ReadFrom(r.Body)
			assert.NoError(t, err)
			received = buf.String()
			w.WriteHeader(http.StatusCreated)
		}))
		defer svr.Close()

		driver := &ArtifactDriver{Client: svr.Client()}
		art := &wfv1.Artifact{
			ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: svr.URL}},
		}
		err := driver.SaveStream(ctx, strings.NewReader(content), art)
		require.NoError(t, err)
		assert.Equal(t, content, received)
	})

	t.Run("returns an error on a non-2xx response", func(t *testing.T) {
		svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer svr.Close()

		driver := &ArtifactDriver{Client: svr.Client()}
		art := &wfv1.Artifact{
			ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: svr.URL}},
		}
		err := driver.SaveStream(ctx, strings.NewReader(content), art)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "saving stream")
	})

	t.Run("follows a 307 redirect when SaveStreamViaFile is set", func(t *testing.T) {
		var received string
		firstRequest := true
		svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if firstRequest {
				w.Header().Add("Location", r.RequestURI)
				w.WriteHeader(http.StatusTemporaryRedirect)
				firstRequest = false
				return
			}
			buf := new(bytes.Buffer)
			_, err := buf.ReadFrom(r.Body)
			assert.NoError(t, err)
			received = buf.String()
			w.WriteHeader(http.StatusCreated)
		}))
		defer svr.Close()

		driver := &ArtifactDriver{Client: svr.Client()}
		art := &wfv1.Artifact{
			ArtifactLocation: wfv1.ArtifactLocation{
				HTTP: &wfv1.HTTPArtifact{URL: svr.URL, SaveStreamViaFile: true},
			},
		}
		err := driver.SaveStream(ctx, strings.NewReader(content), art)
		require.NoError(t, err)
		assert.Equal(t, content, received)
	})
}

func TestSaveStreamNilArtifactLocation(t *testing.T) {
	driver := &ArtifactDriver{Client: http.DefaultClient}
	ctx := logging.TestContext(t.Context())

	t.Run("nil HTTP and nil Artifactory", func(t *testing.T) {
		art := &wfv1.Artifact{}
		err := driver.SaveStream(ctx, bytes.NewReader([]byte("content")), art)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Either Artifactory or HTTP artifact needs to be configured")
	})

	t.Run("both HTTP and Artifactory set", func(t *testing.T) {
		art := &wfv1.Artifact{
			ArtifactLocation: wfv1.ArtifactLocation{
				HTTP:        &wfv1.HTTPArtifact{URL: "https://example.com/artifact"},
				Artifactory: &wfv1.ArtifactoryArtifact{URL: "https://example.com/artifactory"},
			},
		}
		err := driver.SaveStream(ctx, bytes.NewReader([]byte("content")), art)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Either Artifactory or HTTP artifact needs to be configured")
	})
}

// TestSaveInvalidArtifactLocation pins the behavior Save gained by sharing
// buildPutRequest with SaveStream: an ambiguous (both set) or missing location
// is now rejected with an error, where it previously dereferenced nil HTTP or
// silently preferred HTTP over Artifactory.
func TestSaveInvalidArtifactLocation(t *testing.T) {
	driver := &ArtifactDriver{Client: http.DefaultClient}
	ctx := logging.TestContext(t.Context())

	tempFile := filepath.Join(t.TempDir(), "artifact")
	require.NoError(t, os.WriteFile(tempFile, []byte("content"), 0o600))

	t.Run("nil HTTP and nil Artifactory", func(t *testing.T) {
		err := driver.Save(ctx, tempFile, &wfv1.Artifact{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Either Artifactory or HTTP artifact needs to be configured")
	})

	t.Run("both HTTP and Artifactory set", func(t *testing.T) {
		art := &wfv1.Artifact{
			ArtifactLocation: wfv1.ArtifactLocation{
				HTTP:        &wfv1.HTTPArtifact{URL: "https://example.com/artifact"},
				Artifactory: &wfv1.ArtifactoryArtifact{URL: "https://example.com/artifactory"},
			},
		}
		err := driver.Save(ctx, tempFile, art)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Either Artifactory or HTTP artifact needs to be configured")
	})
}

// TestSaveRetry checks that Save retries transient upload failures and stops on permanent ones.
func TestSaveRetry(t *testing.T) {
	t.Setenv("EXECUTOR_RETRY_BACKOFF_DURATION", "1ms")
	t.Setenv("EXECUTOR_RETRY_BACKOFF_STEPS", "3")
	content := "main container log"
	tempFile := filepath.Join(t.TempDir(), "main.log")
	require.NoError(t, os.WriteFile(tempFile, []byte(content), 0o600))

	save := func(t *testing.T, url string) error {
		t.Helper()
		driver := &ArtifactDriver{Client: &http.Client{}}
		art := &wfv1.Artifact{
			ArtifactLocation: wfv1.ArtifactLocation{Artifactory: &wfv1.ArtifactoryArtifact{URL: url}},
		}
		return driver.Save(logging.TestContext(t.Context()), tempFile, art)
	}

	tests := []struct {
		name             string
		statuses         []int // response status per attempt, the last one repeats
		transientPattern string
		wantAttempts     int32
		wantErr          []string
	}{
		{name: "succeeds after 5xx responses", statuses: []int{http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusCreated}, wantAttempts: 3},
		{name: "retries 408 and 429", statuses: []int{http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusCreated}, wantAttempts: 3},
		{name: "gives up after EXECUTOR_RETRY_BACKOFF_STEPS attempts", statuses: []int{http.StatusInternalServerError}, wantAttempts: 3, wantErr: []string{"failed after 3 attempt(s): timed out waiting for the condition: ", "500 Internal Server Error"}},
		{name: "does not retry a 4xx", statuses: []int{http.StatusForbidden}, wantAttempts: 1, wantErr: []string{"failed after 1 attempt(s): ", "403 Forbidden"}},
		{name: "retries a 4xx matching TRANSIENT_ERROR_PATTERN", statuses: []int{http.StatusUnauthorized, http.StatusCreated}, transientPattern: "401 Unauthorized", wantAttempts: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TRANSIENT_ERROR_PATTERN", tt.transientPattern)
			var attempts atomic.Int32
			svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// every attempt must re-send the whole file
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, content, string(body))
				n := int(attempts.Add(1))
				w.WriteHeader(tt.statuses[min(n, len(tt.statuses))-1])
			}))
			defer svr.Close()

			err := save(t, svr.URL)
			if len(tt.wantErr) == 0 {
				require.NoError(t, err)
			} else {
				for _, want := range tt.wantErr {
					require.ErrorContains(t, err, want)
				}
			}
			assert.Equal(t, tt.wantAttempts, attempts.Load())
		})
	}

	t.Run("retries a dropped connection", func(t *testing.T) {
		var attempts atomic.Int32
		svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if attempts.Add(1) == 1 {
				conn, _, err := http.NewResponseController(w).Hijack()
				if assert.NoError(t, err) {
					_ = conn.Close()
				}
				return
			}
			w.WriteHeader(http.StatusCreated)
		}))
		defer svr.Close()

		require.NoError(t, save(t, svr.URL))
		assert.Equal(t, int32(2), attempts.Load())
	})

	t.Run("does not retry when the file cannot be opened", func(t *testing.T) {
		driver := &ArtifactDriver{Client: &http.Client{}}
		art := &wfv1.Artifact{
			ArtifactLocation: wfv1.ArtifactLocation{Artifactory: &wfv1.ArtifactoryArtifact{URL: "http://127.0.0.1:1/missing.log"}},
		}
		err := driver.Save(logging.TestContext(t.Context()), filepath.Join(t.TempDir(), "missing.log"), art)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}

// TestSignedURLRedacted checks that neither an error nor a log line of the
// driver holds the signature of an S3 pre-signed URL, with which whoever reads
// it could read or write the object, and that a failure still counts as
// transient, or not, as before.
func TestSignedURLRedacted(t *testing.T) {
	t.Setenv("EXECUTOR_RETRY_BACKOFF_DURATION", "1ms")
	t.Setenv("EXECUTOR_RETRY_BACKOFF_STEPS", "2")
	const query = "?X-Amz-Credential=key&X-Amz-Expires=3600&X-Amz-Signature=c0ffee"
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer unavailable.Close()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600))
	driver := &ArtifactDriver{Client: &http.Client{}}
	calls := map[string]func(context.Context, *wfv1.Artifact) error{
		"Load": func(ctx context.Context, art *wfv1.Artifact) error {
			return driver.Load(ctx, art, filepath.Join(t.TempDir(), "loaded"))
		},
		"OpenStream": func(ctx context.Context, art *wfv1.Artifact) error {
			_, err := driver.OpenStream(ctx, art)
			return err
		},
		"Save": func(ctx context.Context, art *wfv1.Artifact) error { return driver.Save(ctx, file, art) },
		"SaveStream": func(ctx context.Context, art *wfv1.Artifact) error {
			return driver.SaveStream(ctx, strings.NewReader("x"), art)
		},
	}
	for call, do := range calls {
		for failure, tt := range map[string]struct {
			url      string
			want     string
			attempts string // of Save
		}{
			"status":     {unavailable.URL + "/bucket/object", "503 Service Unavailable", "2"},
			"connection": {gone.URL + "/bucket/object", "connection refused", "2"},
			"bad URL":    {"http://store:port/bucket/object", "invalid port", "1"},
		} {
			for kind, location := range map[string]wfv1.ArtifactLocation{
				"HTTP":        {HTTP: &wfv1.HTTPArtifact{URL: tt.url + query}},
				"Artifactory": {Artifactory: &wfv1.ArtifactoryArtifact{URL: tt.url + query}},
			} {
				t.Run(call+"/"+failure+"/"+kind, func(t *testing.T) {
					var logs bytes.Buffer
					ctx := logging.WithLogger(t.Context(), logging.NewSlogLoggerCustom(logging.Debug, logging.JSON, &logs))
					err := do(ctx, &wfv1.Artifact{ArtifactLocation: location})
					require.ErrorContains(t, err, tt.want)
					require.ErrorContains(t, err, "/bucket/object", "it still says which object")
					assert.NotContains(t, err.Error(), "X-Amz")
					if call == "Save" {
						require.ErrorContains(t, err, "failed after "+tt.attempts+" attempt(s)")
						if tt.attempts != "1" {
							assert.Contains(t, logs.String(), tt.want, "the driver logs what it retries")
						}
					}
					assert.NotContains(t, logs.String(), "X-Amz")
				})
			}
		}
	}
}
