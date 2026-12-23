// Package clilogin is the handoff between `argo auth login` and argo-server's
// SSO endpoints.
//
// The CLI listens on a loopback port and opens the browser at
// /oauth2/redirect with three extra query parameters: the loopback URL, a
// random state, and an ephemeral P-256 public key. The Argo Server keeps that
// pending request in a short-lived browser cookie rather than in server memory.
// After the OIDC login, /oauth2/callback shows a confirmation page whose link
// delivers the state and the Argo token, encrypted to the CLI's key, to the
// loopback URL. The token never appears in plaintext in the browser's history.
package clilogin

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"

	pkgrand "github.com/argoproj/argo-workflows/v4/util/rand"
)

const (
	// TokenPrefix starts every SSO token the Argo Server mints.
	TokenPrefix = "Bearer v2:"
	// TokenIssuer is the `iss` claim of the SSO tokens the Argo Server mints.
	// The `GetUserInfo` response carries it only when the request used such a token.
	TokenIssuer = "argo-server"
	// cookiePrefix marks an OAuth state cookie that holds an encoded CLI login
	// request rather than a UI redirect path. It cannot start a valid redirect path.
	cookiePrefix = "cli."
	// LoginTimeout is how long the Argo Server's login state cookie lives and how
	// long the CLI waits for the browser login to finish.
	LoginTimeout = 3 * time.Minute
)

// Query parameters the CLI adds to /oauth2/redirect.
const (
	ParamRedirect = "cli_redirect"
	ParamState    = "cli_state"
	ParamKey      = "cli_key"
)

// Query parameters the server adds to the loopback callback URL.
const (
	ResponseParamState = "state"
	responseParamToken = "token"
)

// CallbackPath is the only path the CLI's loopback listener serves, so it is
// the only path the Argo Server accepts in ParamRedirect.
const CallbackPath = "/callback"

const (
	keyAlgorithm      = jose.ECDH_ES_A256KW
	contentEncryption = jose.A256GCM
	// maxParamLength bounds each CLI parameter, because the request is stored in
	// a cookie for the duration of the login.
	maxParamLength = 512
	minStateLength = 16
)

// Request is a CLI login request carried through the OIDC login.
type Request struct {
	RedirectURL string `json:"r"`
	State       string `json:"s"`
	Key         string `json:"k"`
}

// Payload is what the server hands to the CLI.
type Payload struct {
	Token  string    `json:"token"`
	Expiry time.Time `json:"expiry"`
}

// ParseRequest reads a CLI login request from /oauth2/redirect query
// parameters. It returns nil, nil when the request isn't a CLI login.
func ParseRequest(q url.Values) (*Request, error) {
	if !q.Has(ParamRedirect) && !q.Has(ParamState) && !q.Has(ParamKey) {
		return nil, nil
	}
	r := &Request{RedirectURL: q.Get(ParamRedirect), State: q.Get(ParamState), Key: q.Get(ParamKey)}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return r, nil
}

// Validate checks that the request is safe to act on.
func (r *Request) Validate() error {
	for _, p := range []struct {
		name string
		val  string
	}{
		{ParamRedirect, r.RedirectURL},
		{ParamState, r.State},
		{ParamKey, r.Key},
	} {
		if p.val == "" {
			return fmt.Errorf("%s is required", p.name)
		}
		if len(p.val) > maxParamLength {
			return fmt.Errorf("%s is longer than %d characters", p.name, maxParamLength)
		}
	}
	if len(r.State) < minStateLength {
		return fmt.Errorf("%s is shorter than %d characters", ParamState, minStateLength)
	}
	if !isSafeState(r.State) {
		return fmt.Errorf("%s contains invalid characters", ParamState)
	}
	if strings.ContainsFunc(r.Key, isControlRune) {
		return fmt.Errorf("%s contains invalid characters", ParamKey)
	}
	if err := validateRedirectURL(r.RedirectURL); err != nil {
		return err
	}
	_, err := r.publicKey()
	return err
}

func isSafeState(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func isControlRune(r rune) bool {
	return r < 0x20 || r == 0x7f
}

// validateRedirectURL accepts only http://<loopback IP>:<port>/callback: a
// plain-HTTP loopback IP address with an explicit port, as described in RFC
// 8252 section 7.3, and the one path the CLI listens on. Host names, including
// "localhost", are rejected because they can resolve elsewhere. Any other path
// or a query is rejected because a crafted login link could otherwise aim the
// token at a local service that forwards requests by path, such as
// `kubectl proxy`.
func validateRedirectURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", ParamRedirect, err)
	}
	if u.Scheme != "http" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return fmt.Errorf("%s must be a plain http:// URL", ParamRedirect)
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%s must use a loopback IP address", ParamRedirect)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("%s must have a port", ParamRedirect)
	}
	if u.Path != CallbackPath || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery {
		return fmt.Errorf("%s must have the path %s and no query", ParamRedirect, CallbackPath)
	}
	return nil
}

// CallbackHost returns the host:port of the validated redirect URL.
func (r *Request) CallbackHost() string {
	u, err := url.Parse(r.RedirectURL)
	if err != nil {
		return ""
	}
	return u.Host
}

func (r *Request) publicKey() (*ecdsa.PublicKey, error) {
	var jwk jose.JSONWebKey
	if err := jwk.UnmarshalJSON([]byte(r.Key)); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", ParamKey, err)
	}
	key, ok := jwk.Key.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%s must be a P-256 public key", ParamKey)
	}
	return key, nil
}

// EncodeCookie serializes the request with cookiePrefix for storage in the OAuth state cookie.
func (r *Request) EncodeCookie() (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// Disable HTML escaping so <, >, and & aren't expanded 6x and push the cookie past 4KB.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(r); err != nil {
		return "", err
	}
	return cookiePrefix + base64.RawURLEncoding.EncodeToString(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

// IsCookieValue reports whether an OAuth state cookie value carries a CLI login request.
func IsCookieValue(value string) bool {
	return strings.HasPrefix(value, cookiePrefix)
}

// DecodeCookie reverses EncodeCookie. It returns nil, false, nil when value is not a CLI login cookie.
func DecodeCookie(value string) (*Request, bool, error) {
	encoded, ok := strings.CutPrefix(value, cookiePrefix)
	if !ok {
		return nil, false, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, true, err
	}
	r := &Request{}
	if err := json.Unmarshal(b, r); err != nil {
		return nil, true, err
	}
	if err := r.Validate(); err != nil {
		return nil, true, err
	}
	return r, true, nil
}

// Seal encrypts p to the request's key and returns the loopback URL to
// deliver the result to.
func (r *Request) Seal(p Payload) (string, error) {
	key, err := r.publicKey()
	if err != nil {
		return "", err
	}
	encrypter, err := jose.NewEncrypter(contentEncryption, jose.Recipient{Algorithm: keyAlgorithm, Key: key}, nil)
	if err != nil {
		return "", err
	}
	plaintext, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	obj, err := encrypter.Encrypt(plaintext)
	if err != nil {
		return "", err
	}
	compact, err := obj.CompactSerialize()
	if err != nil {
		return "", err
	}
	u, err := url.Parse(r.RedirectURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set(ResponseParamState, r.State)
	q.Set(responseParamToken, compact)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Session is the CLI's side of one login attempt.
type Session struct {
	key   *ecdsa.PrivateKey
	state string
}

// NewSession creates a fresh key pair and state.
func NewSession() (*Session, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	state, err := pkgrand.String(32)
	if err != nil {
		return nil, err
	}
	return &Session{key: key, state: state}, nil
}

// Params returns the /oauth2/redirect query parameters for this session.
func (s *Session) Params(redirectURL string) (url.Values, error) {
	jwk, err := jose.JSONWebKey{Key: &s.key.PublicKey}.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return url.Values{ParamRedirect: {redirectURL}, ParamState: {s.state}, ParamKey: {string(jwk)}}, nil
}

// Open checks the state and decrypts the token from the loopback callback's
// query parameters.
func (s *Session) Open(q url.Values) (*Payload, error) {
	if subtle.ConstantTimeCompare([]byte(q.Get(ResponseParamState)), []byte(s.state)) != 1 {
		return nil, errors.New("state does not match this login")
	}
	obj, err := jose.ParseEncryptedCompact(q.Get(responseParamToken), []jose.KeyAlgorithm{keyAlgorithm}, []jose.ContentEncryption{contentEncryption})
	if err != nil {
		return nil, fmt.Errorf("failed to parse token: %w", err)
	}
	plaintext, err := obj.Decrypt(s.key)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt token: %w", err)
	}
	p := &Payload{}
	if err := json.Unmarshal(plaintext, p); err != nil {
		return nil, fmt.Errorf("failed to read token: %w", err)
	}
	if p.Token == "" {
		return nil, errors.New("server returned an empty token")
	}
	return p, nil
}
