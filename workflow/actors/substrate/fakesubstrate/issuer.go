package fakesubstrate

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
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/require"
)

// Issuer is an actor token issuer, as Agent Substrate's: its Handler serves
// its OpenID discovery document and keys, and it signs tokens with a
// throwaway key.
type Issuer struct {
	URL string

	// mu guards key and kid, which Rotate replaces.
	mu  sync.Mutex
	key *ecdsa.PrivateKey
	kid string
}

// NewIssuer returns the issuer whose Handler is served at url.
func NewIssuer(url string) (*Issuer, error) {
	i := &Issuer{URL: url}
	return i, i.Rotate()
}

// Rotate replaces the issuer's signing key with a new one, as an issuer
// that rotates its keys or restarts does: tokens it signs from now on name
// the new key, and its keys document lists only that one.
func (i *Issuer) Rotate() error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.key, i.kid = key, strconv.FormatInt(time.Now().UnixNano(), 36)
	return nil
}

// signingKey is the issuer's current key and its ID.
func (i *Issuer) signingKey() (*ecdsa.PrivateKey, string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.key, i.kid
}

// StartIssuer serves an issuer over TLS until the test ends, or the returned
// server is closed. trustBundle is the path of a PEM file with its
// certificate.
func StartIssuer(t *testing.T) (issuer *Issuer, server *httptest.Server, trustBundle string) {
	t.Helper()
	return StartIssuerBehind(t, func(h http.Handler) http.Handler { return h })
}

// StartIssuerBehind is StartIssuer with the issuer's Handler wrapped in
// wrap, so a test can make the issuer fail or hang.
func StartIssuerBehind(t *testing.T, wrap func(http.Handler) http.Handler) (issuer *Issuer, server *httptest.Server, trustBundle string) {
	t.Helper()
	issuer, err := NewIssuer("")
	require.NoError(t, err)
	server = httptest.NewTLSServer(wrap(issuer.Handler()))
	t.Cleanup(server.Close)
	issuer.URL = server.URL
	trustBundle = filepath.Join(t.TempDir(), "trust-bundle.pem")
	require.NoError(t, os.WriteFile(trustBundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600))
	return issuer, server, trustBundle
}

// Handler serves the issuer's OpenID discovery document and keys.
func (i *Issuer) Handler() http.Handler {
	mux := http.NewServeMux()
	serve := func(path string, document func() any) {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(document())
		})
	}
	serve("/.well-known/openid-configuration", func() any {
		return map[string]any{
			"issuer":                                i.URL,
			"jwks_uri":                              i.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{string(jose.ES256)},
			"subject_types_supported":               []string{"public"},
			"response_types_supported":              []string{"id_token"},
		}
	})
	serve("/keys", func() any {
		key, kid := i.signingKey()
		return jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: kid, Algorithm: string(jose.ES256), Use: "sig"}}}
	})
	return mux
}

// Claims are the claims of the issuer's token for audience that names the
// actor.
func (i *Issuer) Claims(atespace, name, audience string, lifetime time.Duration) jwt.Claims {
	now := time.Now()
	return jwt.Claims{
		Issuer:   i.URL,
		Subject:  "actor/" + atespace + "/" + name,
		Audience: jwt.Audience{audience},
		IssuedAt: jwt.NewNumericDate(now),
		Expiry:   jwt.NewNumericDate(now.Add(lifetime)),
	}
}

// Sign returns the token with claims, signed with the issuer's key.
func (i *Issuer) Sign(claims jwt.Claims) (string, error) {
	key, kid := i.signingKey()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", kid))
	if err != nil {
		return "", err
	}
	return jwt.Signed(signer).Claims(claims).Serialize()
}
