package artifacts

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	gohttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	apiv1 "k8s.io/api/core/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/artifacts/http"
	"github.com/argoproj/argo-workflows/v4/workflow/artifacts/s3"
)

type mockResourceInterface struct{}

func (*mockResourceInterface) GetSecret(ctx context.Context, name, key string) (string, error) {
	// Mock getSecret that doesn't actually read from a store, just return a different value to assert it was called
	return key + "-secret", nil
}

func (*mockResourceInterface) GetConfigMapKey(ctx context.Context, name, key string) (string, error) {
	// We don't need GetConfigMapKey for initialising the driver
	return "", nil
}

func TestNewDriverS3(t *testing.T) {
	art := &wfv1.Artifact{
		ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{
			S3Bucket: wfv1.S3Bucket{
				Endpoint: "endpoint",
				Bucket:   "bucket",
				Region:   "us-east-1",
				AccessKeySecret: &apiv1.SecretKeySelector{
					LocalObjectReference: apiv1.LocalObjectReference{
						Name: "accesskey",
					},
					Key: "access-key",
				},
				SecretKeySecret: &apiv1.SecretKeySelector{
					LocalObjectReference: apiv1.LocalObjectReference{
						Name: "secretkey",
					},
					Key: "secret-key",
				},
				SessionTokenSecret: &apiv1.SecretKeySelector{
					LocalObjectReference: apiv1.LocalObjectReference{
						Name: "sessiontoken",
					},
					Key: "session-token",
				},
			},
			Key: "art",
		}},
	}

	got, err := newDriver(logging.TestContext(t.Context()), art, &mockResourceInterface{})
	require.NoError(t, err)

	artDriver := got.(*s3.ArtifactDriver)
	assert.Equal(t, art.S3.AccessKeySecret.Key+"-secret", artDriver.AccessKey)
	assert.Equal(t, art.S3.SecretKeySecret.Key+"-secret", artDriver.SecretKey)
	assert.Equal(t, art.S3.SessionTokenSecret.Key+"-secret", artDriver.SessionToken)
}

func TestNewDriverS3AddressingStyle(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	for _, style := range []string{"", "path", "virtual-hosted"} {
		t.Run(style, func(t *testing.T) {
			art := &wfv1.Artifact{
				ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{
					S3Bucket: wfv1.S3Bucket{
						Endpoint:        "endpoint",
						Bucket:          "bucket",
						AddressingStyle: style,
					},
					Key: "art",
				}},
			}
			got, err := newDriver(ctx, art, &mockResourceInterface{})
			require.NoError(t, err)
			artDriver := got.(*s3.ArtifactDriver)
			assert.Equal(t, style, artDriver.AddressingStyle)
		})
	}
}

type valueResourceInterface struct {
	value string
}

func (r *valueResourceInterface) GetSecret(ctx context.Context, name, key string) (string, error) {
	return r.value, nil
}

func (*valueResourceInterface) GetConfigMapKey(ctx context.Context, name, key string) (string, error) {
	return "", nil
}

// TestNewDriverHTTPBearerToken checks that the bearer token is trimmed of surrounding whitespace.
func TestNewDriverHTTPBearerToken(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	art := &wfv1.Artifact{
		ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{
			URL: "https://example.com/art",
			Auth: &wfv1.HTTPAuth{
				Bearer: wfv1.BearerAuth{
					TokenSecret: &apiv1.SecretKeySelector{
						LocalObjectReference: apiv1.LocalObjectReference{
							Name: "token",
						},
						Key: "token",
					},
				},
			},
		}},
	}
	for _, value := range []string{"my-token", "my-token\n", "my-token\r\n", " my-token \n"} {
		t.Run(value, func(t *testing.T) {
			got, err := newDriver(ctx, art, &valueResourceInterface{value: value})
			require.NoError(t, err)
			artDriver := got.(*http.ArtifactDriver)
			assert.Equal(t, "my-token", artDriver.BearerToken)
		})
	}
}

func TestExpirationTime(t *testing.T) {
	art := &wfv1.Artifact{
		ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{
			S3Bucket: wfv1.S3Bucket{
				Endpoint:               "endpoint",
				Bucket:                 "bucket",
				Region:                 "us-east-1",
				RoleARN:                "role-arn-test",
				TokenExpirationSeconds: new(int32(3600)), // One hour
			},
			Key: "art",
		}},
	}

	got, err := newDriver(logging.TestContext(t.Context()), art, &mockResourceInterface{})
	require.NoError(t, err)

	artDriver := got.(*s3.ArtifactDriver)
	assert.NotNil(t, artDriver.TokenExpiration)
	assert.Equal(t, time.Hour, *artDriver.TokenExpiration)
}

type mapResourceInterface struct {
	secrets map[string]string
}

func (r *mapResourceInterface) GetSecret(ctx context.Context, name, key string) (string, error) {
	v, ok := r.secrets[name+"/"+key]
	if !ok {
		return "", fmt.Errorf("secret %s/%s not found", name, key)
	}
	return v, nil
}

func (*mapResourceInterface) GetConfigMapKey(ctx context.Context, name, key string) (string, error) {
	return "", nil
}

func generateTestClientCert(t *testing.T) (string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "argo-test-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)

	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return string(certPEM), string(keyPEM)
}

func secretKeySelector(name, key string) *apiv1.SecretKeySelector {
	return &apiv1.SecretKeySelector{
		LocalObjectReference: apiv1.LocalObjectReference{Name: name},
		Key:                  key,
	}
}

func TestNewHTTPClient(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	certPEM, keyPEM := generateTestClientCert(t)

	t.Run("Neither", func(t *testing.T) {
		client, err := newHTTPClient(ctx, nil, &mapResourceInterface{})
		require.NoError(t, err)
		require.NotNil(t, client)
		assert.Nil(t, client.Transport)
	})

	t.Run("ClientCertOnly", func(t *testing.T) {
		auth := &wfv1.HTTPAuth{
			ClientCert: wfv1.ClientCertAuth{
				ClientCertSecret: secretKeySelector("tls", "cert"),
				ClientKeySecret:  secretKeySelector("tls", "key"),
			},
		}
		ri := &mapResourceInterface{secrets: map[string]string{
			"tls/cert": certPEM,
			"tls/key":  keyPEM,
		}}
		client, err := newHTTPClient(ctx, auth, ri)
		require.NoError(t, err)
		transport, ok := client.Transport.(*gohttp.Transport)
		require.True(t, ok)
		require.NotNil(t, transport.TLSClientConfig)
		assert.Len(t, transport.TLSClientConfig.Certificates, 1)
	})

	t.Run("OAuth2Only", func(t *testing.T) {
		auth := &wfv1.HTTPAuth{
			OAuth2: wfv1.OAuth2Auth{
				ClientIDSecret:     secretKeySelector("oauth", "id"),
				ClientSecretSecret: secretKeySelector("oauth", "secret"),
				TokenURLSecret:     secretKeySelector("oauth", "url"),
			},
		}
		ri := &mapResourceInterface{secrets: map[string]string{
			"oauth/id":     "client-id",
			"oauth/secret": "client-secret",
			"oauth/url":    "https://idp.example.com/token",
		}}
		client, err := newHTTPClient(ctx, auth, ri)
		require.NoError(t, err)
		oauthTransport, ok := client.Transport.(*oauth2.Transport)
		require.True(t, ok)
		assert.Nil(t, oauthTransport.Base)
	})

	t.Run("ClientCertAndOAuth2", func(t *testing.T) {
		const accessToken = "combined-token"

		var tokenRequested atomic.Bool
		tokenServer := httptest.NewServer(gohttp.HandlerFunc(func(w gohttp.ResponseWriter, r *gohttp.Request) {
			tokenRequested.Store(true)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(gohttp.StatusOK)
			_, _ = w.Write([]byte(`{"access_token":"` + accessToken + `","token_type":"Bearer","expires_in":3600}`))
		}))
		defer tokenServer.Close()

		clientCertPool := x509.NewCertPool()
		require.True(t, clientCertPool.AppendCertsFromPEM([]byte(certPEM)))

		var artifactRequested atomic.Bool
		artifactServer := httptest.NewUnstartedServer(gohttp.HandlerFunc(func(w gohttp.ResponseWriter, r *gohttp.Request) {
			artifactRequested.Store(true)
			if assert.NotNil(t, r.TLS) {
				assert.NotEmpty(t, r.TLS.PeerCertificates)
			}
			assert.Equal(t, "Bearer "+accessToken, r.Header.Get("Authorization"))
			w.WriteHeader(gohttp.StatusOK)
		}))
		artifactServer.TLS = &tls.Config{
			ClientAuth: tls.RequireAndVerifyClientCert,
			ClientCAs:  clientCertPool,
		}
		artifactServer.StartTLS()
		defer artifactServer.Close()

		auth := &wfv1.HTTPAuth{
			ClientCert: wfv1.ClientCertAuth{
				ClientCertSecret: secretKeySelector("tls", "cert"),
				ClientKeySecret:  secretKeySelector("tls", "key"),
			},
			OAuth2: wfv1.OAuth2Auth{
				ClientIDSecret:     secretKeySelector("oauth", "id"),
				ClientSecretSecret: secretKeySelector("oauth", "secret"),
				TokenURLSecret:     secretKeySelector("oauth", "url"),
			},
		}
		ri := &mapResourceInterface{secrets: map[string]string{
			"tls/cert":     certPEM,
			"tls/key":      keyPEM,
			"oauth/id":     "client-id",
			"oauth/secret": "client-secret",
			"oauth/url":    tokenServer.URL,
		}}

		client, err := newHTTPClient(ctx, auth, ri)
		require.NoError(t, err)

		oauthTransport, ok := client.Transport.(*oauth2.Transport)
		require.True(t, ok, "expected oauth2.Transport when both clientCert and oauth2 are set")
		baseTransport, ok := oauthTransport.Base.(*gohttp.Transport)
		require.True(t, ok, "expected clientCert *http.Transport as oauth2.Transport.Base")
		require.NotNil(t, baseTransport.TLSClientConfig)
		assert.Len(t, baseTransport.TLSClientConfig.Certificates, 1)

		serverCertPool := x509.NewCertPool()
		serverCertPool.AddCert(artifactServer.Certificate())
		baseTransport.TLSClientConfig.RootCAs = serverCertPool

		req, err := gohttp.NewRequestWithContext(ctx, gohttp.MethodGet, artifactServer.URL, nil)
		require.NoError(t, err)
		res, err := client.Do(req)
		require.NoError(t, err)
		defer func() {
			_ = res.Body.Close()
		}()

		assert.Equal(t, gohttp.StatusOK, res.StatusCode)
		assert.True(t, tokenRequested.Load())
		assert.True(t, artifactRequested.Load())
	})

	t.Run("ClientCertAndOAuth2InvalidCert", func(t *testing.T) {
		auth := &wfv1.HTTPAuth{
			ClientCert: wfv1.ClientCertAuth{
				ClientCertSecret: secretKeySelector("tls", "cert"),
				ClientKeySecret:  secretKeySelector("tls", "key"),
			},
			OAuth2: wfv1.OAuth2Auth{
				ClientIDSecret:     secretKeySelector("oauth", "id"),
				ClientSecretSecret: secretKeySelector("oauth", "secret"),
				TokenURLSecret:     secretKeySelector("oauth", "url"),
			},
		}
		ri := &mapResourceInterface{secrets: map[string]string{
			"tls/cert":     "invalid-cert",
			"tls/key":      "invalid-key",
			"oauth/id":     "client-id",
			"oauth/secret": "client-secret",
			"oauth/url":    "https://idp.example.com/token",
		}}
		client, err := newHTTPClient(ctx, auth, ri)
		require.Error(t, err)
		assert.Nil(t, client)
	})
}

func TestNewDriverHTTPClientCertAndOAuth2(t *testing.T) {
	const accessToken = "driver-oauth-token"
	const payload = "artifact-body"

	ctx := logging.TestContext(t.Context())
	certPEM, keyPEM := generateTestClientCert(t)

	tokenServer := httptest.NewServer(gohttp.HandlerFunc(func(w gohttp.ResponseWriter, r *gohttp.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(gohttp.StatusOK)
		_, _ = w.Write([]byte(`{"access_token":"` + accessToken + `","token_type":"Bearer","expires_in":3600}`))
	}))
	defer tokenServer.Close()

	artifactServer := httptest.NewServer(gohttp.HandlerFunc(func(w gohttp.ResponseWriter, r *gohttp.Request) {
		assert.Equal(t, "Bearer "+accessToken, r.Header.Get("Authorization"))
		w.WriteHeader(gohttp.StatusOK)
		_, _ = w.Write([]byte(payload))
	}))
	defer artifactServer.Close()

	art := &wfv1.Artifact{
		ArtifactLocation: wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{
			URL: artifactServer.URL,
			Auth: &wfv1.HTTPAuth{
				ClientCert: wfv1.ClientCertAuth{
					ClientCertSecret: secretKeySelector("tls", "cert"),
					ClientKeySecret:  secretKeySelector("tls", "key"),
				},
				OAuth2: wfv1.OAuth2Auth{
					ClientIDSecret:     secretKeySelector("oauth", "id"),
					ClientSecretSecret: secretKeySelector("oauth", "secret"),
					TokenURLSecret:     secretKeySelector("oauth", "url"),
				},
			},
		}},
	}
	ri := &mapResourceInterface{secrets: map[string]string{
		"tls/cert":     certPEM,
		"tls/key":      keyPEM,
		"oauth/id":     "client-id",
		"oauth/secret": "client-secret",
		"oauth/url":    tokenServer.URL,
	}}

	got, err := newDriver(ctx, art, ri)
	require.NoError(t, err)

	outPath := filepath.Join(t.TempDir(), "artifact")
	require.NoError(t, got.Load(ctx, art, outPath))

	content, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.Equal(t, payload, string(content))
}
