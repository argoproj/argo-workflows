package sso

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/argoproj/argo-workflows/v4/server/auth/types"
	"github.com/argoproj/argo-workflows/v4/util/auth/clilogin"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

const testNamespace = "argo"

type fakeOidcProvider struct {
	//nolint:containedctx
	Ctx       context.Context
	Issuer    string
	LogoutURL string
	ClaimsErr error
}

func (fakeOidcProvider) Endpoint() oauth2.Endpoint {
	return oauth2.Endpoint{}
}

func (fakeOidcProvider) Verifier(config *oidc.Config) *oidc.IDTokenVerifier {
	return nil
}

func (p fakeOidcProvider) Claims(v any) error {
	if p.ClaimsErr != nil {
		return p.ClaimsErr
	}
	metadata, err := json.Marshal(map[string]string{"end_session_endpoint": p.LogoutURL})
	if err != nil {
		return err
	}
	return json.Unmarshal(metadata, v)
}

func fakeOidcFactory(ctx context.Context, issuer string) (providerInterface, error) {
	return fakeOidcProvider{Ctx: ctx, Issuer: issuer}, nil
}

func fakeOidcFactoryWithLogoutURL(ctx context.Context, issuer string) (providerInterface, error) {
	return fakeOidcProvider{Ctx: ctx, Issuer: issuer, LogoutURL: "https://idp.example.com/logout"}, nil
}

func fakeOidcFactoryWithClaimsError(ctx context.Context, issuer string) (providerInterface, error) {
	return fakeOidcProvider{Ctx: ctx, Issuer: issuer, ClaimsErr: errors.New("failed to read provider metadata")}, nil
}

func getSecretKeySelector(secret, key string) apiv1.SecretKeySelector {
	return apiv1.SecretKeySelector{
		LocalObjectReference: apiv1.LocalObjectReference{
			Name: secret,
		},
		Key: key,
	}
}

var ssoConfigSecret = &apiv1.Secret{
	ObjectMeta: metav1.ObjectMeta{
		Namespace: testNamespace,
		Name:      "argo-sso-secret",
	},
	Type: apiv1.SecretTypeOpaque,
	Data: map[string][]byte{
		"client-id":     []byte("sso-client-id-value"),
		"client-secret": []byte("sso-client-secret-value"),
	},
}

func TestLoadSsoClientIdFromSecret(t *testing.T) {
	fakeClient := fake.NewClientset(ssoConfigSecret).CoreV1().Secrets(testNamespace)
	config := Config{
		Issuer:               "https://test-issuer",
		IssuerAlias:          "",
		ClientID:             getSecretKeySelector("argo-sso-secret", "client-id"),
		ClientSecret:         getSecretKeySelector("argo-sso-secret", "client-secret"),
		RedirectURL:          "https://dummy",
		LogoutRedirectURL:    "https://example.com/logged-out",
		CustomGroupClaimName: "argo_groups",
	}
	ssoInterface, err := newSso(logging.TestContext(t.Context()), fakeOidcFactory, config, fakeClient, "/", false)
	require.NoError(t, err)
	ssoObject := ssoInterface.(*sso)
	assert.Equal(t, "sso-client-id-value", ssoObject.config.ClientID)
	assert.Equal(t, "sso-client-secret-value", ssoObject.config.ClientSecret)
	assert.Equal(t, "argo_groups", ssoObject.customClaimName)
	assert.Equal(t, "https://example.com/logged-out", ssoObject.LogoutRedirectURL())
	assert.Empty(t, ssoObject.LogoutURL())
	assert.Empty(t, config.IssuerAlias)
	assert.Equal(t, 10*time.Hour, ssoObject.expiry)
}

func TestLoadSsoLogoutURLFromProviderMetadata(t *testing.T) {
	fakeClient := fake.NewClientset(ssoConfigSecret).CoreV1().Secrets(testNamespace)
	ssoInterface, err := newSso(logging.TestContext(t.Context()), fakeOidcFactoryWithLogoutURL, Config{
		Issuer:       "https://test-issuer",
		ClientID:     getSecretKeySelector("argo-sso-secret", "client-id"),
		ClientSecret: getSecretKeySelector("argo-sso-secret", "client-secret"),
	}, fakeClient, "/argo", false)
	require.NoError(t, err)

	ssoObject := ssoInterface.(*sso)
	assert.Equal(t, "https://idp.example.com/logout", ssoObject.LogoutURL())
	assert.Equal(t, "sso-client-id-value", ssoObject.ClientID())
	assert.Equal(t, "/argo/", ssoObject.baseHRef)
}

func TestLoadSsoWithUnreadableProviderMetadata(t *testing.T) {
	fakeClient := fake.NewClientset(ssoConfigSecret).CoreV1().Secrets(testNamespace)
	hook := logging.NewTestHook()
	ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Warn, logging.Text, hook))
	ssoInterface, err := newSso(ctx, fakeOidcFactoryWithClaimsError, Config{
		Issuer:       "https://test-issuer",
		ClientID:     getSecretKeySelector("argo-sso-secret", "client-id"),
		ClientSecret: getSecretKeySelector("argo-sso-secret", "client-secret"),
	}, fakeClient, "/argo", false)
	require.NoError(t, err)
	assert.Empty(t, ssoInterface.LogoutURL())
	foundWarning := false
	for _, entry := range hook.AllEntries() {
		if entry.Msg == "Failed to read OIDC provider metadata; provider logout disabled" {
			foundWarning = true
			assert.Equal(t, logging.Warn, entry.Level)
		}
	}
	assert.True(t, foundWarning)
}

func TestNewSsoWithIssuerAlias(t *testing.T) {
	// if there's an issuer alias present, the oidc provider will allow validation from either of the issuer or the issuerAlias.
	fakeClient := fake.NewClientset(ssoConfigSecret).CoreV1().Secrets(testNamespace)
	config := Config{
		Issuer:               "https://test-issuer",
		IssuerAlias:          "https://test-issuer-alias",
		ClientID:             getSecretKeySelector("argo-sso-secret", "client-id"),
		ClientSecret:         getSecretKeySelector("argo-sso-secret", "client-secret"),
		RedirectURL:          "https://dummy",
		CustomGroupClaimName: "argo_groups",
	}
	_, err := newSso(logging.TestContext(t.Context()), fakeOidcFactory, config, fakeClient, "/", false)
	require.NoError(t, err)
}

func TestAuthorizeEncryptedToken(t *testing.T) {
	ssoObject := newTestSso(t)
	raw, err := jwt.Encrypted(ssoObject.encrypter).Claims(newTestClaims()).Serialize()
	require.NoError(t, err)

	claims, err := ssoObject.Authorize(Prefix + raw)
	require.NoError(t, err)
	assert.Equal(t, "test-subject", claims.Subject)
	assert.Equal(t, []string{"test-group"}, claims.Groups)
}

// Tokens from v4.1.x used a nested RS256 JWS inside an RSA-OAEP-256 JWE
// (and pre-4.1 an RSA-OAEP-256 JWE alone); both must be rejected at parse
// so that stale cookies force a fresh login rather than a server error.
func TestAuthorizeLegacyAsymmetricTokenFails(t *testing.T) {
	ssoObject := newTestSso(t)
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: privateKey}, nil)
	require.NoError(t, err)
	encrypterOptions := (&jose.EncrypterOptions{Compression: jose.DEFLATE}).WithContentType("JWT")
	legacyEncrypter, err := jose.NewEncrypter(jose.A256GCM, jose.Recipient{Algorithm: jose.RSA_OAEP_256, Key: privateKey.Public()}, encrypterOptions)
	require.NoError(t, err)
	raw, err := jwt.SignedAndEncrypted(signer, legacyEncrypter).Claims(newTestClaims()).Serialize()
	require.NoError(t, err)

	claims, err := ssoObject.Authorize(Prefix + raw)
	require.Error(t, err)
	assert.Nil(t, claims)
	assert.ErrorContains(t, err, "failed to parse encrypted token")
}

func TestAuthorizeTokenEncryptedWithOtherKeyFails(t *testing.T) {
	ssoObject := newTestSso(t)
	otherSso := newTestSso(t)
	raw, err := jwt.Encrypted(otherSso.encrypter).Claims(newTestClaims()).Serialize()
	require.NoError(t, err)

	claims, err := ssoObject.Authorize(Prefix + raw)
	require.Error(t, err)
	assert.Nil(t, claims)
	assert.ErrorContains(t, err, "failed to decrypt token")
}

// A large but realistic claims set (long email, many groups) must serialize
// to a cookie under the 4096-byte browser limit (RFC 6265).
// https://github.com/argoproj/argo-workflows/issues/16744
func TestTokenFitsInCookie(t *testing.T) {
	ssoObject := newTestSso(t)
	groups := make([]string, 60)
	for i := range groups {
		groups[i] = fmt.Sprintf("department-%02d-engineering-owners@example-organization.com", i)
	}
	claims := &types.Claims{
		Claims: jwt.Claims{
			Issuer:  issuer,
			Subject: "00u1abcdefghijklmnop5d7",
			Expiry:  jwt.NewNumericDate(time.Now().Add(24 * time.Hour)),
		},
		Groups:            groups,
		Email:             "somebody.with-a-long-name@example-organization.com",
		EmailVerified:     true,
		Name:              "Somebody With-A-Long-Name",
		PreferredUsername: "somebody.with-a-long-name@example-organization.com",
	}
	raw, err := jwt.Encrypted(ssoObject.encrypter).Claims(claims).Serialize()
	require.NoError(t, err)
	cookie := "authorization=" + Prefix + raw
	assert.Less(t, len(cookie), 4096)

	roundTripped, err := ssoObject.Authorize(Prefix + raw)
	require.NoError(t, err)
	assert.Equal(t, groups, roundTripped.Groups)
}

func newTestSso(t *testing.T) *sso {
	t.Helper()
	encryptionKey := make([]byte, 32)
	_, err := rand.Read(encryptionKey)
	require.NoError(t, err)
	encrypter, err := jose.NewEncrypter(jose.A256GCM, jose.Recipient{Algorithm: jose.DIRECT, Key: encryptionKey}, &jose.EncrypterOptions{Compression: jose.DEFLATE})
	require.NoError(t, err)
	return &sso{encryptionKey: encryptionKey, encrypter: encrypter}
}

func newTestClaims() *types.Claims {
	return &types.Claims{
		Claims: jwt.Claims{
			Issuer:  issuer,
			Subject: "test-subject",
			Expiry:  jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
		Groups: []string{"test-group"},
	}
}

func TestLoadSsoClientIdFromDifferentSecret(t *testing.T) {
	clientIDSecret := &apiv1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      "other-secret",
		},
		Type: apiv1.SecretTypeOpaque,
		Data: map[string][]byte{
			"client-id": []byte("sso-client-id-value"),
		},
	}

	fakeClient := fake.NewClientset(ssoConfigSecret, clientIDSecret).CoreV1().Secrets(testNamespace)
	config := Config{
		Issuer:       "https://test-issuer",
		ClientID:     getSecretKeySelector("other-secret", "client-id"),
		ClientSecret: getSecretKeySelector("argo-sso-secret", "client-secret"),
		RedirectURL:  "https://dummy",
	}
	ssoInterface, err := newSso(logging.TestContext(t.Context()), fakeOidcFactory, config, fakeClient, "/", false)
	require.NoError(t, err)
	ssoObject := ssoInterface.(*sso)
	assert.Equal(t, "sso-client-id-value", ssoObject.config.ClientID)
}

func TestLoadSsoIssuerAndRedirectURLFromSecret(t *testing.T) {
	issuerSecret := &apiv1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      "argo-sso-secret",
		},
		Type: apiv1.SecretTypeOpaque,
		Data: map[string][]byte{
			"client-id":     []byte("sso-client-id-value"),
			"client-secret": []byte("sso-client-secret-value"),
			"issuer":        []byte("https://test-issuer-from-secret"),
			"redirect-url":  []byte("https://dummy-from-secret"),
		},
	}
	fakeClient := fake.NewClientset(issuerSecret).CoreV1().Secrets(testNamespace)
	config := Config{
		IssuerSecret:      getSecretKeySelector("argo-sso-secret", "issuer"),
		ClientID:          getSecretKeySelector("argo-sso-secret", "client-id"),
		ClientSecret:      getSecretKeySelector("argo-sso-secret", "client-secret"),
		RedirectURLSecret: getSecretKeySelector("argo-sso-secret", "redirect-url"),
	}
	ssoInterface, err := newSso(logging.TestContext(t.Context()), fakeOidcFactory, config, fakeClient, "/", false)
	require.NoError(t, err)
	ssoObject := ssoInterface.(*sso)
	assert.Equal(t, "https://test-issuer-from-secret", ssoObject.issuer)
	assert.Equal(t, "https://dummy-from-secret", ssoObject.config.RedirectURL)
}

func TestLoadSsoIssuerLiteralTakesPrecedenceOverIssuerSecret(t *testing.T) {
	fakeClient := fake.NewClientset(ssoConfigSecret).CoreV1().Secrets(testNamespace)
	config := Config{
		Issuer:       "https://test-issuer",
		IssuerSecret: getSecretKeySelector("argo-sso-secret", "nonexistent"),
		ClientID:     getSecretKeySelector("argo-sso-secret", "client-id"),
		ClientSecret: getSecretKeySelector("argo-sso-secret", "client-secret"),
	}
	ssoInterface, err := newSso(logging.TestContext(t.Context()), fakeOidcFactory, config, fakeClient, "/", false)
	require.NoError(t, err)
	ssoObject := ssoInterface.(*sso)
	assert.Equal(t, "https://test-issuer", ssoObject.issuer)
}

func TestLoadSsoIssuerSecretNoKeyFails(t *testing.T) {
	fakeClient := fake.NewClientset(ssoConfigSecret).CoreV1().Secrets(testNamespace)
	config := Config{
		IssuerSecret: getSecretKeySelector("argo-sso-secret", "nonexistent"),
		ClientID:     getSecretKeySelector("argo-sso-secret", "client-id"),
		ClientSecret: getSecretKeySelector("argo-sso-secret", "client-secret"),
	}
	_, err := newSso(logging.TestContext(t.Context()), fakeOidcFactory, config, fakeClient, "/", false)
	require.Error(t, err)
	assert.Regexp(t, "key nonexistent missing in secret argo-sso-secret", err.Error())
}

func TestLoadSsoNoIssuerOrIssuerSecretFails(t *testing.T) {
	fakeClient := fake.NewClientset(ssoConfigSecret).CoreV1().Secrets(testNamespace)
	config := Config{
		ClientID:     getSecretKeySelector("argo-sso-secret", "client-id"),
		ClientSecret: getSecretKeySelector("argo-sso-secret", "client-secret"),
	}
	_, err := newSso(logging.TestContext(t.Context()), fakeOidcFactory, config, fakeClient, "/", false)
	require.Error(t, err)
	assert.Regexp(t, "issuer empty", err.Error())
}

func TestLoadSsoClientIdFromSecretNoKeyFails(t *testing.T) {
	fakeClient := fake.NewClientset(ssoConfigSecret).CoreV1().Secrets(testNamespace)
	config := Config{
		Issuer:       "https://test-issuer",
		ClientID:     getSecretKeySelector("argo-sso-secret", "nonexistent"),
		ClientSecret: getSecretKeySelector("argo-sso-secret", "client-secret"),
		RedirectURL:  "https://dummy",
	}
	_, err := newSso(logging.TestContext(t.Context()), fakeOidcFactory, config, fakeClient, "/", false)
	require.Error(t, err)
	assert.Regexp(t, "key nonexistent missing in secret argo-sso-secret", err.Error())
}

func TestLoadSsoClientIdFromExistingSsoSecretFails(t *testing.T) {
	fakeClient := fake.NewClientset(ssoConfigSecret).CoreV1().Secrets(testNamespace)

	ctx := logging.TestContext(t.Context())
	_, err := fakeClient.Create(ctx, &apiv1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretName},
		Data:       map[string][]byte{},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	config := Config{
		Issuer:       "https://test-issuer",
		ClientID:     getSecretKeySelector("argo-sso-secret", "client-id"),
		ClientSecret: getSecretKeySelector("argo-sso-secret", "client-secret"),
		RedirectURL:  "https://dummy",
	}
	_, err = newSso(logging.TestContext(t.Context()), fakeOidcFactory, config, fakeClient, "/", false)
	require.Error(t, err)
	assert.Regexp(t, "If you have already defined a Secret named sso, delete it and retry", err.Error())
}

func TestGetSessionExpiry(t *testing.T) {
	config := Config{
		SessionExpiry: metav1.Duration{Duration: 5 * time.Hour},
	}
	assert.Equal(t, 5*time.Hour, config.GetSessionExpiry())
}

func TestIsValidFinalRedirectURL(t *testing.T) {
	testCases := []struct {
		name     string
		url      string
		expected bool
	}{
		// Adapted from https://github.com/oauth2-proxy/oauth2-proxy/blob/ab448cf38e7c1f0740b3cc2448284775e39d9661/pkg/app/redirect/validator_test.go#L60-L116
		{"No Redirect", "", false},
		{"Single Slash", "/redirect", true},
		{"Single Slash with query parameters", "/redirect?foo=bar&baz=2", true},
		{"Double Slash (protocol-relative URL)", "//redirect", false},
		{"Absolute HTTP", "http://foo.bar/redirect", false},
		{"Absolute HTTP with subdomain", "http://baz.foo.bar/", false},
		{"Absolute HTTPS", "https://foo.bar/redirect", false},
		{"Absolute HTTPS Port and Domain", "https://evil.corp:3838/redirect", false},
		{"Escape Double Slash", "/\\evil.com", false},
		{"Space Single Slash", "/ /evil.com", false},
		{"Space Double Slash", "/ \\evil.com", false},
		{"Tab Single Slash", "/\t/evil.com", false},
		{"Tab Double Slash", "/\t\\evil.com", false},
		{"Vertical Tab Single Slash", "/\v/evil.com", false},
		{"Vertiacl Tab Double Slash", "/\v\\evil.com", false},
		{"New Line Single Slash", "/\n/evil.com", false},
		{"New Line Double Slash", "/\n\\evil.com", false},
		{"Carriage Return Single Slash", "/\r/evil.com", false},
		{"Carriage Return Double Slash", "/\r\\evil.com", false},
		{"Double Tab", "/\t/\t\\evil.com", false},
		{"Triple Tab 1", "/\t\t/\t/evil.com", false},
		{"Triple Tab 2", "/\t\t\\\t/evil.com", false},
		{"Quad Tab 1", "/\t\t/\t\t\\evil.com", false},
		{"Quad Tab 2", "/\t\t\\\t\t/evil.com", false},
		{"Relative Path", "/./\\evil.com", false},
		{"Relative Subpath", "/./../../\\evil.com", false},
		{"Missing Protocol Root Domain", "foo.bar/redirect", false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, isValidFinalRedirectURL(tc.url))
		})
	}
}

func newConfiguredTestSso(t *testing.T) *sso {
	t.Helper()
	fakeClient := fake.NewClientset(ssoConfigSecret).CoreV1().Secrets(testNamespace)
	config := Config{
		Issuer:       "https://test-issuer",
		ClientID:     getSecretKeySelector("argo-sso-secret", "client-id"),
		ClientSecret: getSecretKeySelector("argo-sso-secret", "client-secret"),
		RedirectURL:  "https://dummy",
	}
	ssoInterface, err := newSso(logging.TestContext(t.Context()), fakeOidcFactory, config, fakeClient, "/", false)
	require.NoError(t, err)
	return ssoInterface.(*sso)
}

func cliLoginQuery(t *testing.T, session *clilogin.Session, redirect string) url.Values {
	t.Helper()
	params, err := session.Params(redirect)
	require.NoError(t, err)
	return params
}

func TestHandleRedirectStoresCLIRequest(t *testing.T) {
	s := newConfiguredTestSso(t)
	session, err := clilogin.NewSession()
	require.NoError(t, err)
	query := cliLoginQuery(t, session, "http://127.0.0.1:8085/callback")

	w := httptest.NewRecorder()
	s.HandleRedirect(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/oauth2/redirect?"+query.Encode(), nil))

	require.Equal(t, http.StatusFound, w.Code)
	cookies := w.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.WithinDuration(t, time.Now().Add(clilogin.LoginTimeout), cookies[0].Expires, 10*time.Second)
	request, isCLI, err := clilogin.DecodeCookie(cookies[0].Value)
	require.True(t, isCLI, "state cookie should hold the CLI request")
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:8085/callback", request.RedirectURL)
	assert.False(t, isValidFinalRedirectURL(cookies[0].Value), "a CLI request must never be followed as a redirect path")
}

func TestHandleRedirectRejectsNonLoopbackCLIRedirect(t *testing.T) {
	s := newConfiguredTestSso(t)
	session, err := clilogin.NewSession()
	require.NoError(t, err)
	query := cliLoginQuery(t, session, "http://evil.example.com:8085/callback")

	w := httptest.NewRecorder()
	s.HandleRedirect(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/oauth2/redirect?"+query.Encode(), nil))

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Empty(t, w.Result().Cookies())
}

func TestHandleRedirectWithoutCLIRequest(t *testing.T) {
	s := newConfiguredTestSso(t)
	w := httptest.NewRecorder()
	s.HandleRedirect(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/oauth2/redirect?redirect=/workflows", nil))

	require.Equal(t, http.StatusFound, w.Code)
	cookies := w.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.Equal(t, "/workflows", cookies[0].Value)
}

func TestConfirmCLILogin(t *testing.T) {
	s := newConfiguredTestSso(t)
	session, err := clilogin.NewSession()
	require.NoError(t, err)
	request, err := clilogin.ParseRequest(cliLoginQuery(t, session, "http://127.0.0.1:8085/callback"))
	require.NoError(t, err)

	w := httptest.NewRecorder()
	expiry := time.Now().Add(time.Hour)
	s.confirmCLILogin(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/oauth2/callback", nil), request, "alice@example.com", clilogin.Payload{Token: Prefix + "abc", Expiry: expiry})

	require.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, w.Header().Get("Location"), "must require confirmation instead of redirecting automatically")
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	assert.Equal(t, "no-referrer", w.Header().Get("Referrer-Policy"))
	assert.Equal(t, "DENY", w.Header().Get("X-Frame-Options"))
	assert.Equal(t, "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'", w.Header().Get("Content-Security-Policy"))

	body := w.Body.String()
	assert.NotContains(t, body, "ZgotmplZ")
	assert.Contains(t, body, "alice@example.com")
	assert.Contains(t, body, "127.0.0.1:8085")
	assert.NotContains(t, body, Prefix+"abc", "token must be encrypted in the confirmation link")

	match := regexp.MustCompile(`id="cli-confirm" href="([^"]+)"`).FindStringSubmatch(body)
	require.Len(t, match, 2)
	location, err := url.Parse(html.UnescapeString(match[1]))
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:8085", location.Host)
	payload, err := session.Open(location.Query())
	require.NoError(t, err)
	assert.Equal(t, Prefix+"abc", payload.Token)
	assert.True(t, expiry.Equal(payload.Expiry))
}

const testOIDCClientID = "argo-sso-test"

type fakeOIDCServer struct {
	*httptest.Server
	key *rsa.PrivateKey
}

func newFakeOIDCServer(t *testing.T) *fakeOIDCServer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	idp := &fakeOIDCServer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                idp.URL,
			"authorization_endpoint":                idp.URL + "/auth",
			"token_endpoint":                        idp.URL + "/token",
			"jwks_uri":                              idp.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/auth", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		redirect, err := url.Parse(q.Get("redirect_uri"))
		if !assert.NoError(t, err) {
			return
		}
		rq := redirect.Query()
		rq.Set("code", "test-code")
		rq.Set("state", q.Get("state"))
		redirect.RawQuery = rq.Encode()
		http.Redirect(w, r, redirect.String(), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: idp.key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
		if !assert.NoError(t, err) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		idToken, err := jwt.Signed(signer).Claims(map[string]any{
			"iss":   idp.URL,
			"aud":   testOIDCClientID,
			"sub":   "alice",
			"email": "alice@example.com",
			"iat":   time.Now().Unix(),
			"exp":   time.Now().Add(time.Hour).Unix(),
		}).Serialize()
		if !assert.NoError(t, err) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 3600, "id_token": idToken})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &idp.key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	idp.Server = httptest.NewServer(mux)
	t.Cleanup(idp.Close)
	return idp
}

func newTestSSOServer(t *testing.T, idp *fakeOIDCServer) (*httptest.Server, *sso) {
	t.Helper()
	var ssoIf Interface
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth2/redirect", func(w http.ResponseWriter, r *http.Request) { ssoIf.HandleRedirect(w, r) })
	mux.HandleFunc("/oauth2/callback", func(w http.ResponseWriter, r *http.Request) { ssoIf.HandleCallback(w, r) })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "UI "+r.URL.Path) })
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	secrets := fake.NewClientset(&apiv1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "argo-server-sso"},
		Data:       map[string][]byte{"client-id": []byte(testOIDCClientID), "client-secret": []byte("secret")},
	}).CoreV1().Secrets(testNamespace)
	var err error
	ssoIf, err = New(logging.TestContext(t.Context()), Config{
		Issuer:       idp.URL,
		ClientID:     apiv1.SecretKeySelector{LocalObjectReference: apiv1.LocalObjectReference{Name: "argo-server-sso"}, Key: "client-id"},
		ClientSecret: apiv1.SecretKeySelector{LocalObjectReference: apiv1.LocalObjectReference{Name: "argo-server-sso"}, Key: "client-secret"},
		RedirectURL:  server.URL + "/oauth2/callback",
	}, secrets, "/", false)
	require.NoError(t, err)
	return server, ssoIf.(*sso)
}

func TestHandleCallbackRejectsTamperedCLICookie(t *testing.T) {
	idp := newFakeOIDCServer(t)
	_, s := newTestSSOServer(t, idp)

	tampered, err := (&clilogin.Request{RedirectURL: "http://evil.example.com:1/", State: strings.Repeat("a", 32), Key: "{}"}).EncodeCookie()
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/oauth2/callback?code=test-code&state=s1", nil)
	req.AddCookie(&http.Cookie{Name: "s1", Value: tampered})
	w := httptest.NewRecorder()
	s.HandleCallback(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Empty(t, w.Header().Get("Location"))
	var authCookie string
	for _, c := range w.Result().Cookies() {
		if c.Name == "authorization" {
			authCookie = c.Value
		}
	}
	require.NotEmpty(t, authCookie, "UI authorization cookie is already set before decoding the CLI cookie")
	_, err = s.Authorize(authCookie)
	require.NoError(t, err)
}

func TestSSOUILoginUnchanged(t *testing.T) {
	idp := newFakeOIDCServer(t)
	argoServer, s := newTestSSOServer(t, idp)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	browser := &http.Client{Jar: jar}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, argoServer.URL+"/oauth2/redirect?redirect=/workflows", nil)
	require.NoError(t, err)
	resp, err := browser.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, argoServer.URL+"/workflows", resp.Request.URL.String())
	assert.Equal(t, "UI /workflows", string(body))
	u, err := url.Parse(argoServer.URL)
	require.NoError(t, err)
	var found bool
	for _, c := range jar.Cookies(u) {
		if c.Name == "authorization" {
			found = true
			_, err := s.Authorize(c.Value)
			require.NoError(t, err)
		}
	}
	assert.True(t, found, "the UI login should still set the authorization cookie")
}

func TestSSOLoginDoesNotDeliverTokenWithoutConfirmation(t *testing.T) {
	idp := newFakeOIDCServer(t)
	argoServer, _ := newTestSSOServer(t, idp)

	var hits atomic.Int32
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	localSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = localSrv.Serve(listener) }()
	t.Cleanup(func() { _ = localSrv.Close() })

	session, err := clilogin.NewSession()
	require.NoError(t, err)
	params, err := session.Params(strings.ReplaceAll("http://ADDR/callback", "ADDR", listener.Addr().String()))
	require.NoError(t, err)

	// Opening a crafted /oauth2/redirect link with an active IdP session stops on
	// the confirmation page without hitting the local listener.
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	browser := &http.Client{Jar: jar}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, argoServer.URL+"/oauth2/redirect?"+params.Encode(), nil)
	require.NoError(t, err)
	resp, err := browser.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), "Log in to the Argo CLI?")
	assert.Zero(t, hits.Load(), "loopback port must not receive the token until the user confirms")
}
