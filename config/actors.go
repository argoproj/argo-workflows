package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/api/validate/content"
	"k8s.io/apimachinery/pkg/util/validation"
)

// ActorsConfig configures actor templates: steps that run in long-lived actors instead of in pods.
// An actor keeps its memory, processes and files between steps when its actor runtime can save them, which is not guaranteed.
// Its actor runtime is Agent Substrate.
//
// BETA: can change incompatibly between minor releases.
type ActorsConfig struct {
	// Substrate connects the workflow controller to the Agent Substrate that runs the actors.
	// Required to use actor templates.
	Substrate *SubstrateConfig `json:"substrate,omitempty"`

	// SignedURLLifetimeSeconds is the longest an actor step's pre-signed S3 artifact URLs stay valid, in seconds.
	// A step's URLs expire sooner, shortly after its deadline plus its grace period, when that comes first.
	// A step with artifacts must finish within it.
	// It must be between 60 and 604800 (7 days), the longest S3 allows.
	// Default is 21600 (6 hours).
	SignedURLLifetimeSeconds *int64 `json:"signedURLLifetimeSeconds,omitempty"`

	// Limits caps the size of actors.
	Limits ActorLimits `json:"limits,omitzero"`
}

// ActorLimits caps the size of actors.
type ActorLimits struct {
	// Max is the largest size an actor template may ask for, key by key.
	// An actor's size is reserved whole on its worker while it runs, unlike a pod's requests and limits, and a suspended actor holds none.
	// An actor whose template sets no size gets 1 CPU and 1Gi of memory, which must be within Max.
	// A size that is set must be more than 0.
	// Unset, there is no limit.
	Max ActorSize `json:"max,omitzero"`
}

// ActorSize is an actor's CPU and memory.
type ActorSize struct {
	// CPU is the actor's CPU.
	CPU *resource.Quantity `json:"cpu,omitempty"`

	// Memory is the actor's memory.
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// SubstrateConfig connects the workflow controller to Agent Substrate's control API and says how actors are made.
// The actors of each namespace live in the Agent Substrate atespace of the same name, which must exist, with the workflow controller as its editor.
type SubstrateConfig struct {
	// Address is the host and port of Agent Substrate's control API, for example `api.ate-system.svc:443`.
	// Required.
	Address string `json:"address,omitempty"`

	// CAFile is the PEM file of the certificate authorities that issue the control API's TLS certificate.
	// It is read once, when the connection is set up, and not again when the file changes.
	// Required.
	CAFile string `json:"caFile,omitempty"`

	// TokenFile holds the token the workflow controller presents to the control API: a projected ServiceAccount token with audience `api.ate-system.svc`.
	// A rotated token is picked up.
	// Required.
	TokenFile string `json:"tokenFile,omitempty"`

	// Issuer is the issuer of the JWTs that name actors, which argo-agent verifies.
	// Required.
	Issuer SubstrateIssuer `json:"issuer,omitzero"`

	// ExecutorImage is the argoexec image mounted into every actor to run its steps.
	// Default is the workflow controller's executor image: `--executor-image`, else `executor.image`, else `quay.io/argoproj/argoexec:<version>`.
	// Either way it must be pinned by digest, for example `quay.io/argoproj/argoexec:v4.2.0@sha256:<digest>`: Agent Substrate requires it, because changing the image invalidates snapshots.
	// The image is used as given; tags are not resolved.
	ExecutorImage string `json:"executorImage,omitempty"`

	// ClusterDomain is the cluster's DNS domain, which actors reach argo-agent under, as `<agent>.argo-agents.<namespace>.svc.<clusterDomain>`.
	// Default is `cluster.local`.
	ClusterDomain string `json:"clusterDomain,omitempty"`

	// WorkerSelector selects, by label, the Agent Substrate worker pools that actors run on.
	// Unset, any worker pool Agent Substrate offers the atespace may run them.
	// At most 10 labels.
	// It applies to actors created after it is set: an actor keeps the selector it was created with.
	WorkerSelector map[string]string `json:"workerSelector,omitempty"`

	// Egress lets every actor reach these hosts over HTTPS on port 443, besides argo-agent and the artifact repository's S3 store.
	// An actor step's artifacts may be in an S3 store other than the artifact repository's only if its host is listed here.
	// The egress gateway intercepts the TLS connection, so when any rule is set, the gateway's and the public trust bundles are mounted into every actor and SSL_CERT_FILE points at them.
	// An actor's egress is fixed when it first runs.
	Egress []SubstrateEgressRule `json:"egress,omitempty"`
}

// SubstrateEgressRule lets actors reach one host over HTTPS on port 443.
type SubstrateEgressRule struct {
	// Host is the host's DNS name, in lowercase, for example `llm-gateway.example`.
	// It must not be in the cluster's Service domain, `svc.<clusterDomain>`, and may be listed only once.
	// Required.
	Host string `json:"host,omitempty"`

	// Credential, if set, replaces the value of a header in each request to the host that carries that header.
	// Agent Substrate's egress gateway replaces it, so the credential never enters the actor.
	// The gateway never adds the header: a request must carry it, with a placeholder value, to get the credential.
	Credential *SubstrateEgressCredential `json:"credential,omitempty"`
}

// SubstrateEgressCredential puts a credential from a Secret in a request header.
type SubstrateEgressCredential struct {
	// Header is the header's name, which must not be `Host`.
	// Default is `Authorization`.
	Header string `json:"header,omitempty"`

	// Prefix goes before the credential in the header's value, for example `Bearer` followed by a space.
	Prefix string `json:"prefix,omitempty"`

	// SecretKeyRef is the Secret key that holds the credential, in the namespace of the workflow whose actor sends the request.
	// Agent Substrate's credential provider reads it, not Argo.
	// Required.
	SecretKeyRef SubstrateSecretKeyRef `json:"secretKeyRef,omitzero"`
}

// SubstrateSecretKeyRef names a key of a Secret in the workflow's namespace.
type SubstrateSecretKeyRef struct {
	// Name is the Secret's name.
	// Required.
	Name string `json:"name,omitempty"`

	// Key is the key in the Secret.
	// Required.
	Key string `json:"key,omitempty"`
}

// SubstrateIssuer is the issuer of the JWTs that name actors.
type SubstrateIssuer struct {
	// URL identifies the issuer and must be an https URL, for example `https://idp.ate-system.svc`.
	// Required.
	URL string `json:"url,omitempty"`

	// TrustBundle holds the certificate authority of the issuer.
	TrustBundle SubstrateTrustBundle `json:"trustBundle,omitzero"`
}

// SubstrateTrustBundle names the ClusterTrustBundle that holds the issuer's certificate authority.
type SubstrateTrustBundle struct {
	// SignerName is the ClusterTrustBundle signer name, for example `servicedns.podcert.ate.dev/identity`.
	// Required.
	SignerName string `json:"signerName,omitempty"`
}

// AdminEgressPort is the port of every actors.substrate.egress rule.
const AdminEgressPort = 443

// maxWorkerSelectorLabels is the most labels Agent Substrate takes in a
// worker selector.
const maxWorkerSelectorLabels = 10

const (
	// DefaultActorsSignedURLLifetime is actors.signedURLLifetimeSeconds's
	// default.
	DefaultActorsSignedURLLifetime = 6 * time.Hour
	minActorsSignedURLLifetime     = time.Minute
	// MaxActorsSignedURLLifetime is the longest an S3 pre-signed URL
	// (Signature Version 4) may last.
	MaxActorsSignedURLLifetime    = 7 * 24 * time.Hour
	defaultSubstrateClusterDomain = "cluster.local"
)

// GetSignedURLLifetime returns the configured signed URL lifetime or its
// default.
func (c *ActorsConfig) GetSignedURLLifetime() time.Duration {
	if c == nil || c.SignedURLLifetimeSeconds == nil {
		return DefaultActorsSignedURLLifetime
	}
	return time.Duration(*c.SignedURLLifetimeSeconds) * time.Second
}

// GetClusterDomain returns the configured cluster domain or its default.
func (c *SubstrateConfig) GetClusterDomain() string {
	return cmp.Or(c.ClusterDomain, defaultSubstrateClusterDomain)
}

// GetHeader returns the credential's header name, or its default.
func (c *SubstrateEgressCredential) GetHeader() string {
	return cmp.Or(c.Header, "Authorization")
}

// HasEgressRule reports whether an actors.substrate.egress rule decides host
// and port: the rule of that host, compared case-insensitively, if the port is
// AdminEgressPort. Agent Substrate lets only one rule decide a host and port,
// so no other rule may be written for them.
func (c *SubstrateConfig) HasEgressRule(host string, port int32) bool {
	return port == AdminEgressPort &&
		slices.ContainsFunc(c.Egress, func(r SubstrateEgressRule) bool { return strings.EqualFold(r.Host, host) })
}

// AdminHosts returns the hosts c lets every actor reach, as the key of the
// setting that lists them and a function that reports whether it lists a
// host on a port: the actors.substrate.egress hosts, on AdminEgressPort.
// admits is nil if c configures no runtime.
func (c *ActorsConfig) AdminHosts() (key string, admits func(host string, port int32) bool) {
	const egressKey = "actors.substrate.egress"
	if c == nil || c.Substrate == nil {
		return egressKey, nil
	}
	return egressKey, c.Substrate.HasEgressRule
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
	out.Substrate = &substrate
	return &out
}

// Validate rejects a missing or malformed setting. A nil config is valid. An
// unset actors.substrate.executorImage is an error: call WithExecutorImage
// first.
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
	if s := c.SignedURLLifetimeSeconds; s != nil {
		// Compared in seconds: a large value would overflow a time.Duration.
		minSeconds, maxSeconds := int64(minActorsSignedURLLifetime/time.Second), int64(MaxActorsSignedURLLifetime/time.Second)
		if *s < minSeconds || *s > maxSeconds {
			return fmt.Errorf("actors.signedURLLifetimeSeconds must be between %d and %d, got %d", minSeconds, maxSeconds, *s)
		}
	}
	return nil
}

// isPort reports whether s is a TCP port number, from 1 to 65535.
func isPort(s string) bool {
	n, err := strconv.ParseUint(s, 10, 16)
	return err == nil && n > 0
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
	host, port, err := net.SplitHostPort(c.Address)
	if err != nil {
		return fmt.Errorf("actors.substrate.address must be host:port: %w", err)
	}
	if host == "" || !isPort(port) {
		return fmt.Errorf("actors.substrate.address must be host:port with a port from 1 to 65535, got %q", c.Address)
	}
	u, err := url.Parse(c.Issuer.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Errorf("actors.substrate.issuer.url must be an https URL, got %q", c.Issuer.URL)
	}
	if u.Port() != "" && !isPort(u.Port()) {
		return fmt.Errorf("actors.substrate.issuer.url must have a port from 1 to 65535, got %q", c.Issuer.URL)
	}
	if err := CheckImageDigest(c.ExecutorImage); err != nil {
		return fmt.Errorf("actors.substrate.executorImage, or the workflow controller's executor image it defaults to: %w", err)
	}
	if err := checkName("actors.substrate.clusterDomain", c.GetClusterDomain(), content.IsDNS1123Subdomain); err != nil {
		return err
	}
	if err := validateWorkerSelector("actors.substrate.workerSelector", c.WorkerSelector); err != nil {
		return err
	}
	svc := "svc." + c.GetClusterDomain()
	hosts := map[string]bool{}
	for i, rule := range c.Egress {
		path := fmt.Sprintf("actors.substrate.egress[%d].host", i)
		if rule.Host == "" {
			return fmt.Errorf("%s is required", path)
		}
		// Agent Substrate takes lowercase DNS names (RFC 1123).
		if err := checkName(path, rule.Host, content.IsDNS1123Subdomain); err != nil {
			return err
		}
		if rule.Host == svc || strings.HasSuffix(rule.Host, "."+svc) {
			// Actors reach Services only through the rules the controller
			// adds, for argo-agent and the artifact stores.
			return fmt.Errorf("%s: %q is in the cluster domain %s, which is not supported", path, rule.Host, svc)
		}
		if hosts[rule.Host] {
			return fmt.Errorf("%s: %q is listed twice", path, rule.Host)
		}
		hosts[rule.Host] = true
		if rule.Credential != nil {
			if err := rule.Credential.validate(fmt.Sprintf("actors.substrate.egress[%d].credential", i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// validate checks what Agent Substrate would otherwise refuse for every
// actor, or for every request that needs the credential.
func (c *SubstrateEgressCredential) validate(path string) error {
	if err := checkName(path+".header", c.GetHeader(), validation.IsHTTPHeaderName); err != nil {
		return err
	}
	if strings.EqualFold(c.Header, "Host") {
		return fmt.Errorf("%s.header: Agent Substrate does not replace the Host header", path)
	}
	if strings.ContainsFunc(c.Prefix, func(r rune) bool { return (r < ' ' && r != '\t') || r == 0x7f }) {
		return fmt.Errorf("%s.prefix must not contain control characters", path)
	}
	if c.SecretKeyRef.Name == "" || c.SecretKeyRef.Key == "" {
		return fmt.Errorf("%s.secretKeyRef.name and key are required", path)
	}
	// Both are path segments of the URI that names the Secret to Agent
	// Substrate, so neither may hold a slash.
	if err := checkName(path+".secretKeyRef.name", c.SecretKeyRef.Name, content.IsDNS1123Subdomain); err != nil {
		return err
	}
	return checkName(path+".secretKeyRef.key", c.SecretKeyRef.Key, validation.IsConfigMapKey)
}

// DefaultActorSize is the size of an actor whose template sets none.
func DefaultActorSize() ActorSize {
	return ActorSize{CPU: new(resource.MustParse("1")), Memory: new(resource.MustParse("1Gi"))}
}

// Get returns the size's resource name, cpu or memory, or nil if it sets
// none.
func (s ActorSize) Get(name apiv1.ResourceName) *resource.Quantity {
	switch name {
	case apiv1.ResourceCPU:
		return s.CPU
	case apiv1.ResourceMemory:
		return s.Memory
	}
	return nil
}

// Exceeds reports whether q, an amount of resource name, cpu or memory, is
// more than s, a max size, allows, and returns the max. A max that is unset
// is no limit.
func (s ActorSize) Exceeds(name apiv1.ResourceName, q resource.Quantity) (*resource.Quantity, bool) {
	limit := s.Get(name)
	return limit, limit != nil && q.Cmp(*limit) > 0
}

// validate checks that a set max is more than 0, and that the default size
// is within it.
func (l ActorLimits) validate() error {
	defaults := DefaultActorSize()
	for _, name := range []apiv1.ResourceName{apiv1.ResourceCPU, apiv1.ResourceMemory} {
		limit := l.Max.Get(name)
		if limit != nil && limit.Sign() <= 0 {
			return fmt.Errorf("actors.limits.max.%s must be more than 0, got %s", name, limit)
		}
		if limit, over := l.Max.Exceeds(name, *defaults.Get(name)); over {
			return fmt.Errorf("actors.limits.max.%s (%s) must be at least the default actor %s (%s)", name, limit, name, defaults.Get(name))
		}
	}
	return nil
}

// checkName returns an error naming path if check, which returns what is
// wrong with a value, refuses value.
func checkName(path, value string, check func(string) []string) error {
	if errs := check(value); len(errs) > 0 {
		return fmt.Errorf("%s: %q is not valid: %s", path, value, strings.Join(errs, "; "))
	}
	return nil
}

// validateWorkerSelector checks the labels of a worker selector, which
// Agent Substrate matches against its worker pools' labels.
func validateWorkerSelector(path string, selector map[string]string) error {
	if len(selector) > maxWorkerSelectorLabels {
		return fmt.Errorf("%s: at most %d labels, got %d", path, maxWorkerSelectorLabels, len(selector))
	}
	for _, key := range slices.Sorted(maps.Keys(selector)) {
		if err := checkName(path, key, content.IsLabelKey); err != nil {
			return err
		}
		if err := checkName(path+"."+key, selector[key], content.IsLabelValue); err != nil {
			return err
		}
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
