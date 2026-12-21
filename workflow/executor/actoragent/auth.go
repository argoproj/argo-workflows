package actoragent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/sync/singleflight"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	tlsutil "github.com/argoproj/argo-workflows/v4/util/tls"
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
// its name. The token's atespace was checked against the workflow's
// namespace when it was verified (Server.authenticate).
func (id identity) owns(at wfv1.ActorTask) bool {
	return at.ActorName == id.name
}

func unauthenticated(format string, args ...any) error {
	return refuse(http.StatusUnauthorized, format, args...)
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

	// verifier is set once the issuer's discovery document is read.
	// Concurrent requests share one discovery (discovery), and a failed one
	// is tried again by the next request.
	verifier  atomic.Pointer[oidc.IDTokenVerifier]
	discovery singleflight.Group
}

// newJWTAuthenticator returns the authenticator of tokens from the issuer
// at issuerURL, whose TLS certificate the PEM bundle at trustBundle
// verifies.
func newJWTAuthenticator(issuerURL, trustBundle, audience string) (*jwtAuthenticator, error) {
	switch {
	case issuerURL == "":
		return nil, errors.New("the actor token issuer's URL is required")
	case audience == "":
		return nil, errors.New("the actor token audience is required")
	}
	tlsConfig, err := tlsutil.GetClientTLSConfig("", "", trustBundle, false)
	if err != nil {
		return nil, fmt.Errorf("the actor token issuer's trust bundle: %w", err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsConfig
	return &jwtAuthenticator{
		issuerURL: issuerURL,
		audience:  audience,
		client:    &http.Client{Transport: transport, Timeout: 30 * time.Second},
	}, nil
}

// verifierFor returns the token verifier, discovering the issuer's keys on
// first use. A request that ends while the discovery runs stops waiting for
// it. A failed discovery is tried again by the next request, so argo-agent
// starts, and serves its HTTP and plugin tasks, while the issuer is
// unreachable. The verifier fetches the issuer's keys again when a token
// names a key it doesn't know, so it follows key rotation.
func (a *jwtAuthenticator) verifierFor(ctx context.Context) (*oidc.IDTokenVerifier, error) {
	if v := a.verifier.Load(); v != nil {
		return v, nil
	}
	// Not tied to any one request: the others share it.
	clientCtx := oidc.ClientContext(context.WithoutCancel(ctx), a.client)
	discovered := a.discovery.DoChan("discover", func() (any, error) {
		if v := a.verifier.Load(); v != nil {
			return v, nil
		}
		provider, err := oidc.NewProvider(clientCtx, a.issuerURL)
		if err != nil {
			return nil, err
		}
		v := provider.VerifierContext(clientCtx, &oidc.Config{ClientID: a.audience, SupportedSigningAlgs: signingAlgs})
		a.verifier.Store(v)
		return v, nil
	})
	select {
	case r := <-discovered:
		if r.Err != nil {
			return nil, refuse(http.StatusServiceUnavailable, "failed to discover the actor token issuer's keys: %w", r.Err)
		}
		return r.Val.(*oidc.IDTokenVerifier), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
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
