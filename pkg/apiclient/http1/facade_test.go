package http1

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	tlsutil "github.com/argoproj/argo-workflows/v4/util/tls"
)

func TestFacade_do(t *testing.T) {
	f := Facade{baseURL: "http://my-url"}
	u, err := f.url("GET", "/{namespace}/{name}", &metav1.ObjectMeta{Namespace: "my-ns", Labels: map[string]string{"foo": "1"}})
	require.NoError(t, err)
	assert.Equal(t, "http://my-url/my-ns/?labels.foo=1", u.String())

	u, err = f.url("DELETE", "/{namespace}/{name}", &metav1.ObjectMeta{Namespace: "my-ns", Labels: map[string]string{"foo": "1"}})
	require.NoError(t, err)
	assert.Equal(t, "http://my-url/my-ns/?labels.foo=1", u.String())
}

func TestNewFacade(t *testing.T) {
	clientCert, clientKey := writeClientKeyPair(t)
	caCert := clientCert

	t.Run("loads client certificate", func(t *testing.T) {
		f, err := NewFacade(FacadeConfig{
			InsecureSkipVerify: true,
			ClientCert:         clientCert,
			ClientKey:          clientKey,
			CACert:             caCert,
		})
		require.NoError(t, err)
		require.NotNil(t, f.tlsConfig)
		assert.True(t, f.tlsConfig.InsecureSkipVerify)
		assert.Equal(t, uint16(tls.VersionTLS12), f.tlsConfig.MinVersion)
		assert.Len(t, f.tlsConfig.Certificates, 1)
		assert.NotNil(t, f.tlsConfig.RootCAs)
	})

	t.Run("rejects incomplete client certificate pair", func(t *testing.T) {
		_, err := NewFacade(FacadeConfig{ClientCert: clientCert})
		require.ErrorContains(t, err, "requires both clientCert and clientKey")
	})

	t.Run("uses custom client without building default TLS config", func(t *testing.T) {
		customClient := &http.Client{}
		f, err := NewFacade(FacadeConfig{
			HTTPClient: customClient,
			ClientCert: "not-used.crt",
		})
		require.NoError(t, err)
		assert.Same(t, customClient, f.httpClient)
		assert.Nil(t, f.tlsConfig)
	})
}

func TestFacade_client(t *testing.T) {
	proxyErr := errors.New("proxy error")
	f := Facade{
		proxy: func(*http.Request) (*url.URL, error) {
			return nil, proxyErr
		},
		tlsConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com", nil)
	require.NoError(t, err)

	client, err := f.client(req, false)
	require.ErrorIs(t, err, proxyErr)
	assert.Nil(t, client)

	f.proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
	client, err = f.client(req, true)
	require.NoError(t, err)
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	assert.True(t, transport.DisableKeepAlives)
	assert.Same(t, f.tlsConfig, transport.TLSClientConfig)
}

func TestFacade_proxyFunc(t *testing.T) {
	proxyFunc := func(_ *http.Request) (*url.URL, error) {
		return nil, nil
	}
	tests := []struct {
		name  string
		proxy func(*http.Request) (*url.URL, error)
		want  func(*http.Request) (*url.URL, error)
	}{
		{
			name:  "use proxy settings from environment variables",
			proxy: nil,
			want:  http.ProxyFromEnvironment,
		},
		{
			name:  "use specific proxy",
			proxy: proxyFunc,
			want:  proxyFunc,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := Facade{proxy: tt.want}
			got := f.proxyFunc()
			if reflect.ValueOf(got).Pointer() != reflect.ValueOf(tt.want).Pointer() {
				t.Errorf("Facade.proxyURL() = %p, want %p", got, tt.want)
			}
		})
	}
}

func TestFacade_do_RFC9110HeaderValues(t *testing.T) {
	tests := []struct {
		name        string
		headerName  string
		headerValue string
	}{
		{
			name:        "simple token value",
			headerName:  "X-Request-ID",
			headerValue: "abc-123",
		},
		{
			name:        "single URI value containing colon",
			headerName:  "Example-URI",
			headerValue: "http://example.com/a.html",
		},
		// Example values from: https://datatracker.ietf.org/doc/html/rfc9110#section-5.5-10
		{
			name:        "URI list value with comma and multiple colons",
			headerName:  "Example-URIs",
			headerValue: "\"http://example.com/a.html,foo\",\"http://without-a-comma.example.com/\"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get(tt.headerName); got != tt.headerValue {
					http.Error(w, fmt.Sprintf("unexpected header %s: got %q want %q", tt.headerName, got, tt.headerValue), http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("{}"))
			}))
			defer srv.Close()

			f := Facade{
				baseURL:    srv.URL,
				headers:    []string{fmt.Sprintf("%s:%s", tt.headerName, tt.headerValue)},
				httpClient: srv.Client(),
			}

			ctx := logging.TestContext(t.Context())
			var out map[string]any
			err := f.Get(ctx, struct{}{}, &out, "/")
			require.NoError(t, err, "RFC 9110-compliant header value should be accepted and preserved")
		})
	}
}

func TestFacade_do_InvalidHeaderFormat(t *testing.T) {
	tests := []struct {
		name   string
		header string
	}{
		{
			name:   "missing separator colon",
			header: "Authorization",
		},
		{
			name:   "empty header name",
			header: ":Bearer abc",
		},
		{
			name:   "empty header entry",
			header: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := Facade{
				baseURL: "http://my-url",
				headers: []string{tt.header},
			}

			ctx := logging.TestContext(t.Context())
			var out map[string]any
			err := f.Get(ctx, struct{}{}, &out, "/")
			require.Error(t, err)
			require.ErrorContains(t, err, "additional headers must be colon(:)-separated")
		})
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func requireRejectedWithinTimeout(t *testing.T, post func() error) {
	t.Helper()
	errc := make(chan error, 1)
	go func() { errc <- post() }()
	select {
	case err := <-errc:
		require.Error(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("PostFile did not return after the upload was rejected")
	}
}

func assertGoroutinesSettle(t *testing.T, before int) {
	t.Helper()
	// assert.Eventually polls from its own goroutine, which NumGoroutine would count.
	for deadline := time.Now().Add(10 * time.Second); runtime.NumGoroutine() > before && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	assert.LessOrEqual(t, runtime.NumGoroutine(), before, "goroutines still running after PostFile returned")
}

func TestFacade_PostFile(t *testing.T) {
	t.Run("streams the content as a multipart file with the facade's headers", func(t *testing.T) {
		type received struct {
			method, path, authorization, custom, filename string
			content                                       []byte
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
			got <- received{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Custom"), header.Filename, content}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"my-artifact","key":"uploads/argo/1234/data.csv"}`))
		}))
		defer srv.Close()
		f := Facade{baseURL: srv.URL, authorization: "Bearer my-token", headers: []string{"X-Custom:my-value"}}
		content := bytes.Repeat([]byte("0123456789"), 100_000)

		var out struct {
			Name string `json:"name"`
			Key  string `json:"key"`
		}
		err := f.PostFile(logging.TestContext(t.Context()), "/upload-artifacts/argo/my-wftmpl/my-artifact", "file", "data.csv", bytes.NewReader(content), &out)

		require.NoError(t, err)
		r := <-got
		assert.Equal(t, http.MethodPost, r.method)
		assert.Equal(t, "/upload-artifacts/argo/my-wftmpl/my-artifact", r.path)
		assert.Equal(t, "Bearer my-token", r.authorization)
		assert.Equal(t, "my-value", r.custom)
		assert.Equal(t, "data.csv", r.filename)
		assert.Equal(t, content, r.content)
		assert.Equal(t, "my-artifact", out.Name)
		assert.Equal(t, "uploads/argo/1234/data.csv", out.Key)
	})

	t.Run("returns the status and plain-text body of an error response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			http.Error(w, "Artifact 'my-artifact' not found in WorkflowTemplate argo/my-wftmpl arguments.artifacts", http.StatusNotFound)
		}))
		defer srv.Close()
		f := Facade{baseURL: srv.URL}

		err := f.PostFile(logging.TestContext(t.Context()), "/", "file", "data.csv", strings.NewReader("x"), nil)

		require.ErrorContains(t, err, "404 Not Found")
		require.ErrorContains(t, err, "Artifact 'my-artifact' not found in WorkflowTemplate argo/my-wftmpl arguments.artifacts")
	})

	t.Run("reports a redirect instead of sending the authorization to its target", func(t *testing.T) {
		for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
			for _, customClient := range []*http.Client{nil, {}} {
				redirected := make(chan string, 1)
				target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					redirected <- r.Header.Get("Authorization")
					_, _ = w.Write([]byte(`{}`))
				}))
				defer target.Close()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					http.Redirect(w, r, target.URL, status)
				}))
				defer srv.Close()
				f := Facade{baseURL: srv.URL, authorization: "Bearer my-token", httpClient: customClient}

				err := f.PostFile(logging.TestContext(t.Context()), "/", "file", "data.csv", strings.NewReader("x"), nil)

				require.ErrorContains(t, err, http.StatusText(status))
				assert.Empty(t, redirected)
			}
		}
	})

	t.Run("caps the error response body it reports", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			http.Error(w, strings.Repeat("x", 64<<10), http.StatusInternalServerError)
		}))
		defer srv.Close()
		f := Facade{baseURL: srv.URL}

		err := f.PostFile(logging.TestContext(t.Context()), "/", "file", "data.csv", strings.NewReader("x"), nil)

		require.ErrorContains(t, err, "500 Internal Server Error")
		assert.Less(t, len(err.Error()), 2<<10)
	})

	t.Run("reports the explanation of a server that rejects the body while it is still being sent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_ = http.NewResponseController(w).Flush()
			time.Sleep(100 * time.Millisecond)
			_, _ = w.Write([]byte("upload exceeds the limit"))
		}))
		defer srv.Close()
		f := Facade{baseURL: srv.URL}

		var postErr error
		requireRejectedWithinTimeout(t, func() error {
			postErr = f.PostFile(logging.TestContext(t.Context()), "/", "file", "big.bin", io.LimitReader(zeroReader{}, 1<<30), nil)
			return postErr
		})

		require.ErrorContains(t, postErr, "upload exceeds the limit")
	})

	t.Run("returns without leaking a goroutine when the server rejects the body before reading it", func(t *testing.T) {
		before := runtime.NumGoroutine()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, http.StatusText(http.StatusRequestEntityTooLarge), http.StatusRequestEntityTooLarge)
		}))
		f := Facade{baseURL: srv.URL}

		var postErr error
		requireRejectedWithinTimeout(t, func() error {
			postErr = f.PostFile(logging.TestContext(t.Context()), "/", "file", "big.bin", io.LimitReader(zeroReader{}, 1<<30), nil)
			return postErr
		})
		srv.Close()

		require.ErrorContains(t, postErr, "413")
		assertGoroutinesSettle(t, before)
	})

	t.Run("returns without leaking a goroutine when the HTTP client answers without reading or closing the body", func(t *testing.T) {
		before := runtime.NumGoroutine()
		f := Facade{baseURL: "http://argo-server", httpClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusRequestEntityTooLarge,
				Status:     "413 Request Entity Too Large",
				Body:       io.NopCloser(strings.NewReader("Request Entity Too Large")),
			}, nil
		})}}

		requireRejectedWithinTimeout(t, func() error {
			return f.PostFile(logging.TestContext(t.Context()), "/", "file", "big.bin", io.LimitReader(zeroReader{}, 1<<30), nil)
		})

		assertGoroutinesSettle(t, before)
	})

	t.Run("returns the error from reading the content", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}))
		defer srv.Close()
		f := Facade{baseURL: srv.URL}
		readErr := errors.New("disk read error")

		err := f.PostFile(logging.TestContext(t.Context()), "/", "file", "data.csv", io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(readErr)), nil)

		require.ErrorIs(t, err, readErr)
	})
}

func writeClientKeyPair(t *testing.T) (string, string) {
	t.Helper()
	keyPair, err := tlsutil.GenerateX509KeyPair()
	require.NoError(t, err)
	privateKey, ok := keyPair.PrivateKey.(*ecdsa.PrivateKey)
	require.True(t, ok)
	keyDER, err := x509.MarshalECPrivateKey(privateKey)
	require.NoError(t, err)

	tmpDir := t.TempDir()
	certPath := filepath.Join(tmpDir, "client.crt")
	keyPath := filepath.Join(tmpDir, "client.key")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: keyPair.Certificate[0]}), 0o600))
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certPath, keyPath
}

func TestNewHTTPClient(t *testing.T) {
	clientCert, clientKey := writeClientKeyPair(t)

	t.Run("configures TLS, proxy, and CheckRedirect", func(t *testing.T) {
		proxyFunc := func(*http.Request) (*url.URL, error) { return nil, nil }
		checkRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		c, err := NewHTTPClient(FacadeConfig{
			InsecureSkipVerify: true,
			ClientCert:         clientCert,
			ClientKey:          clientKey,
			CACert:             clientCert,
			Proxy:              proxyFunc,
		}, checkRedirect)
		require.NoError(t, err)
		require.NotNil(t, c.CheckRedirect)

		transport, ok := c.Transport.(*http.Transport)
		require.True(t, ok)
		assert.True(t, transport.DisableKeepAlives)
		assert.True(t, transport.TLSClientConfig.InsecureSkipVerify)
		assert.Len(t, transport.TLSClientConfig.Certificates, 1)
		assert.NotNil(t, transport.TLSClientConfig.RootCAs)
		assert.Equal(t, reflect.ValueOf(proxyFunc).Pointer(), reflect.ValueOf(transport.Proxy).Pointer())
	})

	t.Run("rejects incomplete client certificate pair", func(t *testing.T) {
		_, err := NewHTTPClient(FacadeConfig{ClientCert: clientCert}, nil)
		require.ErrorContains(t, err, "requires both clientCert and clientKey")
	})

	t.Run("copies custom HTTPClient when CheckRedirect is set", func(t *testing.T) {
		customClient := &http.Client{}
		c, err := NewHTTPClient(FacadeConfig{HTTPClient: customClient}, func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		})
		require.NoError(t, err)
		assert.NotSame(t, customClient, c)
		assert.Nil(t, customClient.CheckRedirect)
		assert.NotNil(t, c.CheckRedirect)
	})
}
