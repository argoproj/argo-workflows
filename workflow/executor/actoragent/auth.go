package actoragent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// subjectPrefix starts the subject of every actor token: the egress
// gateway names the actor as actor/<atespace>/<name>.
const subjectPrefix = "actor"

// signingAlgs are the token signatures argo-agent accepts.
var signingAlgs = []string{
	oidc.ES256, oidc.ES384, oidc.ES512,
	oidc.RS256, oidc.RS384, oidc.RS512,
	oidc.PS256, oidc.PS384, oidc.PS512,
	oidc.EdDSA,
}

// identity is the actor a verified token names.
type identity struct {
	atespace string
	name     string
}

// owns reports whether the task is the actor's: dispatched to an actor of
// its name, in the scope the controller recorded for it.
func (id identity) owns(at wfv1.ActorTask) bool {
	return at.ActorName == id.name && at.Scope == id.atespace
}

// authError is why a request's token was refused, with the HTTP status to
// answer.
type authError struct {
	status int
	err    error
}

func (e *authError) Error() string { return e.err.Error() }
func (e *authError) Unwrap() error { return e.err }

func unauthenticated(format string, args ...any) error {
	return &authError{status: http.StatusUnauthorized, err: fmt.Errorf(format, args...)}
}

// authenticator verifies the token the egress gateway put in a request's
// Authorization header in place of the executor's placeholder.
type authenticator interface {
	authenticate(ctx context.Context, header string) (identity, error)
}

// jwtAuthenticator verifies actor tokens signed by the issuer, whose keys
// it finds through the issuer's OpenID discovery document: the token must
// be unexpired, issued by the issuer, for the audience, and name an actor.
type jwtAuthenticator struct {
	issuerURL string
	audience  string
	client    *http.Client
	// now is the clock expiry is checked against; nil for time.Now.
	now func() time.Time

	mu       sync.Mutex
	verifier *oidc.IDTokenVerifier
}

// newJWTAuthenticator returns the authenticator of tokens from the issuer
// at issuerURL, whose TLS certificate the PEM bundle at trustBundle
// verifies (the system's roots if empty).
func newJWTAuthenticator(issuerURL, trustBundle, audience string) (*jwtAuthenticator, error) {
	switch {
	case issuerURL == "":
		return nil, errors.New("the actor token issuer's URL is required")
	case audience == "":
		return nil, errors.New("the actor token audience is required")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if trustBundle != "" {
		pem, err := os.ReadFile(trustBundle)
		if err != nil {
			return nil, fmt.Errorf("failed to read the actor token issuer's trust bundle: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("the actor token issuer's trust bundle %s holds no PEM certificate", trustBundle)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &jwtAuthenticator{
		issuerURL: issuerURL,
		audience:  audience,
		client:    &http.Client{Transport: transport, Timeout: 30 * time.Second},
	}, nil
}

// verifierFor returns the token verifier, discovering the issuer's keys on
// first use. A failed discovery is tried again on the next request, so
// argo-agent starts, and serves its HTTP and plugin tasks, while the issuer
// is unreachable.
func (a *jwtAuthenticator) verifierFor(ctx context.Context) (*oidc.IDTokenVerifier, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.verifier != nil {
		return a.verifier, nil
	}
	provider, err := oidc.NewProvider(oidc.ClientContext(context.WithoutCancel(ctx), a.client), a.issuerURL)
	if err != nil {
		return nil, &authError{status: http.StatusServiceUnavailable, err: fmt.Errorf("failed to discover the actor token issuer's keys: %w", err)}
	}
	a.verifier = provider.VerifierContext(oidc.ClientContext(context.WithoutCancel(ctx), a.client), &oidc.Config{
		ClientID:             a.audience,
		SupportedSigningAlgs: signingAlgs,
		Now:                  a.now,
	})
	return a.verifier, nil
}

func (a *jwtAuthenticator) authenticate(ctx context.Context, header string) (identity, error) {
	raw, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || raw == "" {
		return identity{}, unauthenticated("the request carries no actor token: it must come through the egress gateway")
	}
	verifier, err := a.verifierFor(ctx)
	if err != nil {
		return identity{}, err
	}
	token, err := verifier.Verify(ctx, raw)
	if err != nil {
		return identity{}, unauthenticated("the actor token is not valid: %w", err)
	}
	id, err := parseSubject(token.Subject)
	if err != nil {
		return identity{}, unauthenticated("%w", err)
	}
	return id, nil
}

// parseSubject returns the actor a token's subject, actor/<atespace>/<name>,
// names.
func parseSubject(sub string) (identity, error) {
	parts := strings.Split(sub, "/")
	if len(parts) != 3 || parts[0] != subjectPrefix || parts[1] == "" || parts[2] == "" {
		return identity{}, fmt.Errorf("the actor token's subject %q doesn't name an actor: it must be %s/<atespace>/<name>", sub, subjectPrefix)
	}
	return identity{atespace: parts[1], name: parts[2]}, nil
}
