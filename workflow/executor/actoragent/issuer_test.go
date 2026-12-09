package actoragent

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/require"
)

// testIssuer is an actor token issuer, as Substrate's: it serves its
// OpenID discovery document and keys over TLS, and signs tokens with a
// throwaway ECDSA key.
type testIssuer struct {
	server *httptest.Server
	key    *ecdsa.PrivateKey
	// trustBundle is the path of a PEM file holding the server's
	// certificate.
	trustBundle string
}

func newTestIssuer(t *testing.T) *testIssuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	iss := &testIssuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                iss.url(),
			"jwks_uri":                              iss.url() + "/keys",
			"id_token_signing_alg_values_supported": []string{"ES256"},
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &key.PublicKey, KeyID: "test", Algorithm: string(jose.ES256), Use: "sig"},
		}})
	})
	iss.server = httptest.NewTLSServer(mux)
	t.Cleanup(iss.server.Close)
	iss.trustBundle = filepath.Join(t.TempDir(), "trust-bundle.pem")
	require.NoError(t, os.WriteFile(iss.trustBundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: iss.server.Certificate().Raw}), 0o600))
	return iss
}

func (iss *testIssuer) url() string { return iss.server.URL }

// tokenClaims are the claims of a token the issuer signs.
type tokenClaims struct {
	issuer   string
	subject  string
	audience string
	expiry   time.Time
}

// token signs a token with the claims.
func (iss *testIssuer) token(t *testing.T, c tokenClaims) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: iss.key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "test"))
	require.NoError(t, err)
	raw, err := jwt.Signed(signer).Claims(jwt.Claims{
		Issuer:   c.issuer,
		Subject:  c.subject,
		Audience: jwt.Audience{c.audience},
		Expiry:   jwt.NewNumericDate(c.expiry),
		IssuedAt: jwt.NewNumericDate(time.Now()),
	}).Serialize()
	require.NoError(t, err)
	return raw
}
