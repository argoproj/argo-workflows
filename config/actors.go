package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// ActorsConfig configures actor templates: steps that run in long-lived
// Agent Substrate actors, which keep their memory, processes and files
// between steps, instead of in pods.
//
// EXPERIMENTAL and not yet functional: the workflow controller refuses to
// start while `actors` is set. Every key may change in incompatible ways.
type ActorsConfig struct {
	// Substrate connects the workflow controller to the Agent Substrate that
	// runs the actors.
	Substrate *SubstrateConfig `json:"substrate,omitempty"`

	// Limits sizes actors.
	Limits ActorLimits `json:"limits,omitzero"`

	// CrashPollInterval is how often the workflow controller asks Agent
	// Substrate whether the actor of a running step crashed. It must be at
	// least 1s. Default is 10s.
	CrashPollInterval *metav1.Duration `json:"crashPollInterval,omitempty"`
}

// SubstrateConfig connects the workflow controller to Agent Substrate's
// control API and says how actors are made.
//
// EXPERIMENTAL and not yet functional. See Config.Actors.
type SubstrateConfig struct {
	// Address is the host and port of Agent Substrate's control API, for
	// example `api.ate-system.svc:443`. Required.
	Address string `json:"address,omitempty"`

	// CAFile is the PEM file of the certificate authorities that issue the
	// control API's TLS certificate. Required.
	CAFile string `json:"caFile,omitempty"`

	// TokenFile holds the token the workflow controller presents to the
	// control API: a projected ServiceAccount token with audience
	// `api.ate-system.svc`. It is read again for every call, so a rotated
	// token is picked up. Required.
	TokenFile string `json:"tokenFile,omitempty"`

	// CallTimeout is the longest the workflow controller waits for an answer
	// to a call to the control API, so an Agent Substrate that cannot be
	// reached, or does not answer, holds up a workflow only that long: the
	// actor step then stays Pending and is retried with backoff. A call that
	// waits for a snapshot to be stored, to fork or checkpoint an actor, may
	// take up to 10m instead. It must be more than 0 and at most 1m. Default
	// is 10s.
	CallTimeout *metav1.Duration `json:"callTimeout,omitempty"`

	// Issuer is the issuer of the JWTs that name actors, which argo-agent
	// verifies. Required.
	Issuer SubstrateIssuer `json:"issuer,omitzero"`

	// ExecutorImage is the argoexec image mounted into every actor to run its
	// steps. Default is the workflow controller's executor image
	// (`--executor-image`). Either way it must be pinned by digest, for
	// example `quay.io/argoproj/argoexec:v4.2.0@sha256:<digest>`: Agent
	// Substrate requires it, because changing the image invalidates
	// snapshots. The image is used as given; tags are not resolved.
	ExecutorImage string `json:"executorImage,omitempty"`

	// executorImageDefaulted says that ExecutorImage is the workflow
	// controller's executor image, set by WithExecutorImage.
	executorImageDefaulted bool

	// ClusterDomain is the cluster's DNS domain, which actors reach argo-agent
	// under, as `<agent>.argo-agents.<namespace>.svc.<clusterDomain>`.
	// Default is `cluster.local`.
	ClusterDomain string `json:"clusterDomain,omitempty"`

	// Atespaces maps each Kubernetes namespace whose workflows may run actor
	// steps to the Agent Substrate atespace its actors live in. The atespace
	// must exist, and the workflow controller must be its editor. Never reuse
	// the name of a deleted atespace. Namespaces not listed cannot run actor
	// steps. Several namespaces may share an atespace, but Agent Substrate
	// then does not isolate them from each other, and an atespace must never
	// be shared with another user of the same Agent Substrate. The `"*"` key
	// and `{{namespace}}` in an atespace are not implemented yet.
	Atespaces map[string]string `json:"atespaces,omitempty"`

	// Egress lets every actor reach these hosts over HTTPS on port 443,
	// besides argo-agent and its artifact stores. The egress gateway
	// intercepts the TLS connection, so actors trust its certificate
	// authority: the gateway's and the public trust bundles are mounted into
	// every actor, and SSL_CERT_FILE points at them. A rule can put a
	// credential from a Secret in the workflow's namespace in a request
	// header, which Agent Substrate's credential provider reads; the
	// credential never enters the actor. An actor's egress is fixed when it
	// first runs.
	Egress []SubstrateEgressRule `json:"egress,omitempty"`
}

// SubstrateEgressRule lets actors reach one host over HTTPS on port 443.
//
// EXPERIMENTAL and not yet functional. See Config.Actors.
type SubstrateEgressRule struct {
	// Host is the host's DNS name, in lowercase, for example
	// `llm-gateway.example.com`. Required.
	Host string `json:"host,omitempty"`

	// Credential, if set, replaces the value of a header in each request to
	// the host that carries that header. The gateway never adds the header:
	// a request must carry it, with a placeholder value, to get the
	// credential.
	Credential *SubstrateEgressCredential `json:"credential,omitempty"`
}

// SubstrateEgressCredential puts a credential in a request header.
//
// EXPERIMENTAL and not yet functional. See Config.Actors.
type SubstrateEgressCredential struct {
	// Header is the header's name. Default is `Authorization`.
	Header string `json:"header,omitempty"`

	// Prefix goes before the credential in the header's value, for example
	// `Bearer ` (with its space).
	Prefix string `json:"prefix,omitempty"`

	// SecretKeyRef is the Secret key, in the workflow's namespace, that holds
	// the credential. Agent Substrate's credential provider reads it, and
	// needs `get` on Secrets in that namespace. Required.
	SecretKeyRef SubstrateSecretKeyRef `json:"secretKeyRef,omitzero"`
}

// defaultEgressCredentialHeader is the header a credential goes in when its
// rule names none.
const defaultEgressCredentialHeader = "Authorization"

// GetHeader returns the credential's header name, or its default.
func (c *SubstrateEgressCredential) GetHeader() string {
	if c.Header == "" {
		return defaultEgressCredentialHeader
	}
	return c.Header
}

// SubstrateSecretKeyRef names a key of a Secret in the workflow's namespace.
//
// EXPERIMENTAL and not yet functional. See Config.Actors.
type SubstrateSecretKeyRef struct {
	// Name is the Secret's name. Required.
	Name string `json:"name,omitempty"`

	// Key is the key in the Secret. Required.
	Key string `json:"key,omitempty"`

	// Optional must not be true: a rule's credential is never optional.
	Optional *bool `json:"optional,omitempty"`
}

// SubstrateGateway selects Agent Substrate's egress gateway pods.
//
// EXPERIMENTAL and not yet functional. See Config.Actors.
type SubstrateGateway struct {
	// Namespace is the namespace of the egress gateway pods, for example
	// `ate-system`. Required.
	Namespace string `json:"namespace,omitempty"`

	// PodSelector holds the labels of the egress gateway pods, for example
	// `app: atenet-egress`. Required.
	PodSelector map[string]string `json:"podSelector,omitempty"`
}

// SubstrateIssuer is the issuer of the JWTs that name actors.
//
// EXPERIMENTAL and not yet functional. See Config.Actors.
type SubstrateIssuer struct {
	// URL identifies the issuer, for example `https://idp.ate-system.svc`.
	// Required.
	URL string `json:"url,omitempty"`

	// TrustBundle holds the certificate authority of the issuer.
	TrustBundle SubstrateTrustBundle `json:"trustBundle,omitzero"`
}

// SubstrateTrustBundle names the ClusterTrustBundle that holds the issuer's
// certificate authority.
//
// EXPERIMENTAL and not yet functional. See Config.Actors.
type SubstrateTrustBundle struct {
	// SignerName is the ClusterTrustBundle signer name, for example
	// `servicedns.podcert.ate.dev/identity`. Required.
	SignerName string `json:"signerName,omitempty"`
}

//
// EXPERIMENTAL and not yet functional. See Config.Actors.
type ActorLimits struct {
	// Default is the size of an actor whose template sets none, key by key.
	// Default is 1 CPU and 1Gi of memory.
	Default ActorSize `json:"default,omitzero"`

	// Max is the largest size an actor may ask for. Unset, there is no limit.
	Max ActorSize `json:"max,omitzero"`

	// Namespaces overrides Max, key by key, for the namespaces listed.
	Namespaces map[string]ActorNamespaceLimits `json:"namespaces,omitempty"`
}

// ActorNamespaceLimits are a namespace's own limits.
//
// EXPERIMENTAL and not yet functional. See Config.Actors.
type ActorNamespaceLimits struct {
	// Max overrides actors.limits.max, key by key, in the namespace.
	Max ActorSize `json:"max,omitzero"`
}

// ActorSize is an actor's CPU and memory.
//
// EXPERIMENTAL and not yet functional. See Config.Actors.
type ActorSize struct {
	// CPU is the actor's CPU.
	CPU *resource.Quantity `json:"cpu,omitempty"`

	// Memory is the actor's memory.
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// ActorLimit is the size an actor in one namespace gets when its template
// sets none, and the largest size it may ask for.
type ActorLimit struct {
	// Default is set, key by key.
	Default ActorSize
	// Max may be unset, key by key: no limit.
	Max ActorSize
}

const (
	defaultActorsCrashPollInterval  = 10 * time.Second
	minActorsCrashPollInterval      = time.Second
	defaultSubstrateCallTimeout     = 10 * time.Second
	maxSubstrateCallTimeout         = time.Minute
	defaultSubstrateAgentPort       = 8080
	defaultSubstrateClusterDomain   = "cluster.local"
	maxSubstrateWorkerSelectorTerms = 10 // Agent Substrate's Selector.match_labels maxProperties
)

var (
	defaultActorCPU    = resource.MustParse("1")
	defaultActorMemory = resource.MustParse("1Gi")
)

// GetCrashPollInterval returns the configured crash poll interval or its
// default.
func (c *ActorsConfig) GetCrashPollInterval() time.Duration {
	if c == nil || c.CrashPollInterval == nil {
		return defaultActorsCrashPollInterval
	}
	return c.CrashPollInterval.Duration
}

// GetCallTimeout returns the configured control API call timeout or its
// default.
func (c *SubstrateConfig) GetCallTimeout() time.Duration {
	if c == nil || c.CallTimeout == nil {
		return defaultSubstrateCallTimeout
	}
	return c.CallTimeout.Duration
}

// GetClusterDomain returns the configured cluster domain or its default.
func (c *SubstrateConfig) GetClusterDomain() string {
	if c.ClusterDomain == "" {
		return defaultSubstrateClusterDomain
	}
	return c.ClusterDomain
}

// For returns the limits of a namespace: its own max laid over Max, key by
// key, and Default with the built-in default sizes where it sets none.
func (l ActorLimits) For(namespace string) ActorLimit {
	out := ActorLimit{Default: l.Default, Max: l.Max}
	if ns, ok := l.Namespaces[namespace]; ok {
		out.Max.CPU = firstQuantity(ns.Max.CPU, out.Max.CPU)
		out.Max.Memory = firstQuantity(ns.Max.Memory, out.Max.Memory)
	}
	out.Default.CPU = firstQuantity(out.Default.CPU, &defaultActorCPU)
	out.Default.Memory = firstQuantity(out.Default.Memory, &defaultActorMemory)
	return out
}

func firstQuantity(qs ...*resource.Quantity) *resource.Quantity {
	for _, q := range qs {
		if q != nil {
			return q
		}
	}
	return nil
}

// WithExecutorImage returns a copy of c whose actors.substrate.executorImage
// is image, the workflow controller's executor image, when c sets none.
func (c *ActorsConfig) WithExecutorImage(image string) *ActorsConfig {
	if c == nil || c.Substrate == nil || c.Substrate.ExecutorImage != "" {
		return c
	}
	out := *c
	substrate := *c.Substrate
	substrate.ExecutorImage = image
	substrate.executorImageDefaulted = true
	out.Substrate = &substrate
	return &out
}

// Validate rejects a missing or malformed setting, and the settings that are
// not implemented yet. A nil config is valid. An unset
// actors.substrate.executorImage is an error: call WithExecutorImage first.
func (c *ActorsConfig) Validate() error {
	if c == nil {
		return nil
	}
	if c.Substrate == nil {
		return errors.New("actors.substrate is required")
	}
	if err := c.Substrate.validate(); err != nil {
		return err
	}
	if err := c.Limits.validate(); err != nil {
		return err
	}
	if c.CrashPollInterval != nil && c.CrashPollInterval.Duration < minActorsCrashPollInterval {
		return fmt.Errorf("actors.crashPollInterval must be at least %s, got %s", minActorsCrashPollInterval, c.CrashPollInterval.Duration)
	}
	return nil
}

func (c *SubstrateConfig) validate() error {
	for _, f := range []struct{ key, value string }{
		{"address", c.Address},
		{"caFile", c.CAFile},
		{"tokenFile", c.TokenFile},
		{"issuer.url", c.Issuer.URL},
		{"issuer.trustBundle.signerName", c.Issuer.TrustBundle.SignerName},
		{"executorImage", c.ExecutorImage},
	} {
		if f.value == "" {
			return fmt.Errorf("actors.substrate.%s is required", f.key)
		}
	}
	if _, _, err := net.SplitHostPort(c.Address); err != nil {
		return fmt.Errorf("actors.substrate.address must be host:port: %w", err)
	}
	if u, err := url.Parse(c.Issuer.URL); err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("actors.substrate.issuer.url must be an https URL, got %q", c.Issuer.URL)
	}
	if err := CheckImageDigest(c.ExecutorImage); err != nil {
		if c.executorImageDefaulted {
			return fmt.Errorf("actors.substrate.executorImage is not set, so actors use the workflow controller's executor image, which must then be pinned by digest: %w", err)
		}
		return fmt.Errorf("actors.substrate.executorImage: %w", err)
	}
	if t := c.CallTimeout; t != nil && (t.Duration <= 0 || t.Duration > maxSubstrateCallTimeout) {
		return fmt.Errorf("actors.substrate.callTimeout must be more than 0s and at most %s, got %s", maxSubstrateCallTimeout, t.Duration)
	}
	if errs := validation.IsDNS1123Subdomain(c.GetClusterDomain()); len(errs) > 0 {
		return fmt.Errorf("actors.substrate.clusterDomain: %s", strings.Join(errs, "; "))
	}
	for _, ns := range slices.Sorted(maps.Keys(c.Atespaces)) {
		if err := validateAtespace(ns, c.Atespaces[ns]); err != nil {
			return err
		}
	}
	hosts := map[string]bool{}
	for i, rule := range c.Egress {
		if err := rule.validate(fmt.Sprintf("actors.substrate.egress[%d]", i)); err != nil {
			return err
		}
		if svc := "svc." + c.GetClusterDomain(); rule.Host == svc || strings.HasSuffix(rule.Host, "."+svc) {
			// The controller adds the rule that lets actors reach argo-agent;
			// Substrate allows one rule per host.
			return fmt.Errorf("actors.substrate.egress[%d].host: %q is in the cluster domain %s, which is not supported: actors reach argo-agent through a rule the controller adds", i, rule.Host, svc)
		}
		if hosts[rule.Host] {
			return fmt.Errorf("actors.substrate.egress[%d].host: %q is listed twice", i, rule.Host)
		}
		hosts[rule.Host] = true
	}
	return nil
}

func (r SubstrateEgressRule) validate(path string) error {
	if r.Host == "" {
		return fmt.Errorf("%s.host is required", path)
	}
	// Agent Substrate takes lowercase DNS names (RFC 1123).
	if errs := validation.IsDNS1123Subdomain(r.Host); len(errs) > 0 {
		return fmt.Errorf("%s.host: %q must be a lowercase DNS name: %s", path, r.Host, strings.Join(errs, "; "))
	}
	c := r.Credential
	if c == nil {
		return nil
	}
	if c.SecretKeyRef.Name == "" || c.SecretKeyRef.Key == "" {
		return fmt.Errorf("%s.credential.secretKeyRef.name and key are required", path)
	}
	if c.SecretKeyRef.Optional != nil && *c.SecretKeyRef.Optional {
		return fmt.Errorf("%s.credential.secretKeyRef.optional: true is not supported: the credential is required", path)
	}
	return nil
}

func validateAtespace(namespace, atespace string) error {
	if namespace == "*" {
		return errors.New(`actors.substrate.atespaces: "*" is not implemented yet`)
	}
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return fmt.Errorf("actors.substrate.atespaces: %q is not a namespace name: %s", namespace, strings.Join(errs, "; "))
	}
	path := "actors.substrate.atespaces." + namespace
	if atespace == "" {
		return fmt.Errorf("%s is required", path)
	}
	if strings.Contains(atespace, "{{") {
		return fmt.Errorf("%s: {{namespace}} is not implemented yet", path)
	}
	// Agent Substrate names atespaces with DNS labels (k8s-short-name).
	if errs := validation.IsDNS1123Label(atespace); len(errs) > 0 {
		return fmt.Errorf("%s: %s", path, strings.Join(errs, "; "))
	}
	return nil
}

func (l ActorLimits) validate() error {
	if err := l.Default.validate("actors.limits.default"); err != nil {
		return err
	}
	if err := l.Max.validate("actors.limits.max"); err != nil {
		return err
	}
	if err := l.For("").validate("actors.limits"); err != nil {
		return err
	}
	for _, ns := range slices.Sorted(maps.Keys(l.Namespaces)) {
		path := "actors.limits.namespaces." + ns
		if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
			return fmt.Errorf("actors.limits.namespaces: %q is not a namespace name: %s", ns, strings.Join(errs, "; "))
		}
		if err := l.Namespaces[ns].Max.validate(path + ".max"); err != nil {
			return err
		}
		if err := l.For(ns).validate(path); err != nil {
			return err
		}
	}
	return nil
}

func (s ActorSize) validate(path string) error {
	if s.CPU != nil && s.CPU.Sign() <= 0 {
		return fmt.Errorf("%s.cpu must be positive, got %s", path, s.CPU)
	}
	if s.Memory != nil && s.Memory.Sign() <= 0 {
		return fmt.Errorf("%s.memory must be positive, got %s", path, s.Memory)
	}
	return nil
}

// validate checks that the default size is within the max.
func (l ActorLimit) validate(path string) error {
	if l.Max.CPU != nil && l.Default.CPU.Cmp(*l.Max.CPU) > 0 {
		return fmt.Errorf("%s: the default cpu (%s) must not exceed the max cpu (%s)", path, l.Default.CPU, l.Max.CPU)
	}
	if l.Max.Memory != nil && l.Default.Memory.Cmp(*l.Max.Memory) > 0 {
		return fmt.Errorf("%s: the default memory (%s) must not exceed the max memory (%s)", path, l.Default.Memory, l.Max.Memory)
	}
	return nil
}

// CheckImageDigest returns an error unless image is pinned by digest, as
// Agent Substrate requires of every image an actor uses.
func CheckImageDigest(image string) error {
	if _, err := name.NewDigest(image); err != nil {
		return fmt.Errorf("image %q must be pinned by digest (name@sha256:<digest>): %w", image, err)
	}
	return nil
}
