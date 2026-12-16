package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// ActorsConfig configures actor templates: steps that run in long-lived Agent Substrate actors, which keep their memory, processes and files between steps, instead of in pods.
// Actor templates are available only while `actors.substrate` is set; without it, the workflow controller refuses every workflow with an actor template.
// The key is parsed strictly: an unknown key or a value of the wrong type stops the workflow controller, as for any other key.
// A setting that parses but cannot be used does not stop it: the workflow controller logs the error and keeps running, with actor templates unavailable.
// The workflow controller applies a changed `actors` key without a restart, but keeps the last good one if the changed one cannot be used.
// See [Actor Templates](https://argo-workflows.readthedocs.io/en/latest/actor-template/) for more details.
//
// BETA: off by default, and may change in incompatible ways in future minor releases.
type ActorsConfig struct {
	// Substrate connects the workflow controller to the Agent Substrate that runs the actors.
	// Required to use actor templates.
	Substrate *SubstrateConfig `json:"substrate,omitempty"`

	// Limits sizes actors.
	Limits ActorLimits `json:"limits,omitzero"`

	// SignedURLLifetime is the longest an actor step's pre-signed S3 artifact URLs stay valid.
	// A step's URLs expire sooner, shortly after its deadline plus its grace period, when that comes first.
	// A step with artifacts must finish within it.
	// It must be between 1m and 168h, the longest S3 allows.
	// Default is 6h.
	SignedURLLifetime *metav1.Duration `json:"signedURLLifetime,omitempty"`
}

// SubstrateConfig connects the workflow controller to Agent Substrate's control API and says how actors are made.
//
// See Config.Actors.
type SubstrateConfig struct {
	// Address is the host and port of Agent Substrate's control API, for example `api.ate-system.svc:443`.
	// Required.
	Address string `json:"address,omitempty"`

	// CAFile is the PEM file of the certificate authorities that issue the control API's TLS certificate.
	// Required.
	CAFile string `json:"caFile,omitempty"`

	// TokenFile holds the token the workflow controller presents to the control API: a projected ServiceAccount token with audience `api.ate-system.svc`.
	// It is read again for every call, so a rotated token is picked up.
	// Required.
	TokenFile string `json:"tokenFile,omitempty"`

	// CallTimeout is the longest the workflow controller waits for an answer to a call to the control API.
	// If Agent Substrate cannot be reached or does not answer in time, the call fails, and the actor step stays Pending and is retried with backoff.
	// A call that resumes an actor may take up to 40s, or CallTimeout if longer.
	// A call that waits for a snapshot to be stored, to suspend, checkpoint or fork an actor, may take up to 10m.
	// It must be more than 0 and at most 1m.
	// Default is 10s.
	CallTimeout *metav1.Duration `json:"callTimeout,omitempty"`

	// Issuer is the issuer of the JWTs that name actors, which argo-agent verifies.
	// Required.
	Issuer SubstrateIssuer `json:"issuer,omitzero"`

	// ExecutorImage is the argoexec image mounted into every actor to run its steps.
	// Default is the workflow controller's executor image (`--executor-image`).
	// Either way it must be pinned by digest, for example `quay.io/argoproj/argoexec:v4.2.0@sha256:<digest>`: Agent Substrate requires it, because changing the image invalidates snapshots.
	// The image is used as given; tags are not resolved.
	ExecutorImage string `json:"executorImage,omitempty"`

	// executorImageDefaulted says that ExecutorImage is the workflow
	// controller's executor image, set by WithExecutorImage.
	executorImageDefaulted bool

	// ClusterDomain is the cluster's DNS domain, which actors reach argo-agent under, as `<agent>.argo-agents.<namespace>.svc.<clusterDomain>`.
	// Default is `cluster.local`.
	ClusterDomain string `json:"clusterDomain,omitempty"`

	// Atespaces maps each Kubernetes namespace whose workflows may run actor steps to the Agent Substrate atespace its actors live in.
	// The `"*"` key maps every namespace not listed, and `{{namespace}}` in an atespace is replaced by the namespace's name.
	// Unset, it is `{"*": "{{namespace}}"}`: each namespace's actors live in the atespace of the same name.
	// Without `"*"`, namespaces not listed cannot run actor steps.
	// The atespace must exist, and the workflow controller must be its editor.
	// Never reuse the name of a deleted atespace, as a re-created namespace would with `{{namespace}}`: map it to a new name.
	// Several namespaces may share an atespace, but Agent Substrate then does not isolate them from each other, and an atespace must never be shared with another user of the same Agent Substrate, such as kagent, which also names atespaces after namespaces.
	Atespaces map[string]string `json:"atespaces,omitempty"`

	// WorkerSelector selects, by label, the Agent Substrate worker pools that actors run on, in the namespaces that set no workerSelector of their own (Namespaces).
	// Unset, any worker pool Agent Substrate offers the atespace may run them.
	// An actor's placement is fixed when it is created.
	WorkerSelector map[string]string `json:"workerSelector,omitempty"`

	// WorkerPools names the worker pools a workflow may pick for its actors with the `workflows.argoproj.io/actor-pool` annotation, on the workflow or on an actor template, in place of the namespace's worker selector.
	WorkerPools map[string]SubstrateWorkerPool `json:"workerPools,omitempty"`

	// Namespaces sets where the actors of the namespaces listed run.
	Namespaces map[string]SubstrateNamespace `json:"namespaces,omitempty"`

	// Egress lets every actor reach these hosts over HTTPS on port 443, besides argo-agent and the artifact repository's S3 store.
	// An actor step's artifacts may be in an S3 store other than the artifact repository's only if its host is listed here.
	// The egress gateway intercepts the TLS connection, so actors trust its certificate authority: the gateway's and the public trust bundles are mounted into every actor, and SSL_CERT_FILE points at them.
	// A rule can put a credential from a Secret in the workflow's namespace in a request header, which Agent Substrate's credential provider reads; the credential never enters the actor.
	// An actor's egress is fixed when it first runs.
	Egress []SubstrateEgressRule `json:"egress,omitempty"`
}

// SubstrateWorkerPool is a worker pool that workflows may pick by name.
//
// See Config.Actors.
type SubstrateWorkerPool struct {
	// WorkerSelector selects the pool's Agent Substrate worker pools by label.
	// Required.
	WorkerSelector map[string]string `json:"workerSelector,omitempty"`

	// Namespaces lists the namespaces whose workflows may pick the pool.
	// Unset, every namespace may.
	Namespaces []string `json:"namespaces,omitempty"`
}

// SubstrateNamespace is where one namespace's actors run.
//
// See Config.Actors.
type SubstrateNamespace struct {
	// WorkerSelector replaces actors.substrate.workerSelector for the namespace's actors.
	WorkerSelector map[string]string `json:"workerSelector,omitempty"`
}

// SubstrateEgressRule lets actors reach one host over HTTPS on port 443.
//
// See Config.Actors.
type SubstrateEgressRule struct {
	// Host is the host's DNS name, in lowercase, for example `llm-gateway.example`.
	// Required.
	Host string `json:"host,omitempty"`

	// Credential, if set, replaces the value of a header in each request to the host that carries that header.
	// The gateway never adds the header: a request must carry it, with a placeholder value, to get the credential.
	Credential *SubstrateEgressCredential `json:"credential,omitempty"`
}

// SubstrateEgressCredential puts a credential in a request header.
//
// See Config.Actors.
type SubstrateEgressCredential struct {
	// Header is the header's name.
	// Default is `Authorization`.
	Header string `json:"header,omitempty"`

	// Prefix goes before the credential in the header's value, for example `Bearer` followed by a space.
	Prefix string `json:"prefix,omitempty"`

	// SecretKeyRef is the Secret key, in the workflow's namespace, that holds the credential.
	// Agent Substrate's credential provider reads it, and needs `get` on Secrets in that namespace.
	// Required.
	SecretKeyRef SubstrateSecretKeyRef `json:"secretKeyRef,omitzero"`
}

// AdminEgressPort is the port of every actors.substrate.egress rule.
const AdminEgressPort = 443

// maxWorkerSelectorLabels is the most labels Agent Substrate takes in a
// worker selector.
const maxWorkerSelectorLabels = 10

// WorkerSelectorFor returns the worker selector of an actor created in
// namespace on pool, a name in WorkerPools, or on the namespace's own or
// the default worker selector if pool is empty. It is nil for any worker
// pool. It refuses a pool that is not configured, or that the namespace may
// not pick.
func (c *SubstrateConfig) WorkerSelectorFor(namespace, pool string) (map[string]string, error) {
	if pool == "" {
		if ns, ok := c.Namespaces[namespace]; ok && len(ns.WorkerSelector) > 0 {
			return ns.WorkerSelector, nil
		}
		return c.WorkerSelector, nil
	}
	p, ok := c.WorkerPools[pool]
	if !ok {
		return nil, fmt.Errorf("worker pool %q is not in actors.substrate.workerPools; %s", pool, c.workerPoolsHint(namespace))
	}
	if len(p.Namespaces) > 0 && !slices.Contains(p.Namespaces, namespace) {
		return nil, fmt.Errorf("namespace %q may not use worker pool %q; %s", namespace, pool, c.workerPoolsHint(namespace))
	}
	return p.WorkerSelector, nil
}

// WorkerPoolsFor returns the names of the worker pools namespace may pick,
// sorted.
func (c *SubstrateConfig) WorkerPoolsFor(namespace string) []string {
	var pools []string
	for _, name := range slices.Sorted(maps.Keys(c.WorkerPools)) {
		if ns := c.WorkerPools[name].Namespaces; len(ns) == 0 || slices.Contains(ns, namespace) {
			pools = append(pools, name)
		}
	}
	return pools
}

func (c *SubstrateConfig) workerPoolsHint(namespace string) string {
	pools := c.WorkerPoolsFor(namespace)
	if len(pools) == 0 {
		return fmt.Sprintf("namespace %q may use no named worker pool", namespace)
	}
	return fmt.Sprintf("namespace %q may use %s", namespace, strings.Join(pools, ", "))
}

// EgressRuleFor returns the actors.substrate.egress rule that decides host
// and port, or nil: the rule of that host, compared case-insensitively, if
// the port is AdminEgressPort. Agent Substrate lets only one rule decide a
// host and port, so no other rule may be written for them.
func (c *SubstrateConfig) EgressRuleFor(host string, port int32) *SubstrateEgressRule {
	if c == nil || port != AdminEgressPort {
		return nil
	}
	i := slices.IndexFunc(c.Egress, func(r SubstrateEgressRule) bool { return strings.EqualFold(r.Host, host) })
	if i < 0 {
		return nil
	}
	return &c.Egress[i]
}

const (
	// AnyNamespace is the key of actors.substrate.atespaces that maps every
	// namespace not listed.
	AnyNamespace = "*"
	// namespacePlaceholder in an atespace is replaced by the namespace.
	namespacePlaceholder = "{{namespace}}"
)

// ErrNamespaceNotMapped means actors.substrate.atespaces maps no atespace to
// the namespace.
var ErrNamespaceNotMapped = errors.New("namespace not mapped to an atespace")

// defaultAtespaces is actors.substrate.atespaces when it is unset.
var defaultAtespaces = map[string]string{AnyNamespace: namespacePlaceholder}

// atespaces returns actors.substrate.atespaces, or its default.
func (c *SubstrateConfig) atespaces() map[string]string {
	if len(c.Atespaces) == 0 {
		return defaultAtespaces
	}
	return c.Atespaces
}

// MapsAnyNamespace reports whether every namespace is mapped to an
// atespace: actors.substrate.atespaces has the "*" key, or is unset.
func (c *SubstrateConfig) MapsAnyNamespace() bool {
	_, ok := c.atespaces()[AnyNamespace]
	return ok
}

// AtespaceFor returns the atespace namespace is mapped to: its own entry in
// actors.substrate.atespaces, else the "*" entry, with {{namespace}}
// replaced. It fails if the namespace is not mapped, or is mapped to a name
// that is not a valid atespace name.
func (c *SubstrateConfig) AtespaceFor(namespace string) (string, error) {
	atespaces := c.atespaces()
	value, ok := atespaces[namespace]
	if !ok {
		if value, ok = atespaces[AnyNamespace]; !ok {
			return "", fmt.Errorf("namespace %q is not in actors.substrate.atespaces: %w", namespace, ErrNamespaceNotMapped)
		}
	}
	atespace := strings.ReplaceAll(value, namespacePlaceholder, namespace)
	// Agent Substrate names atespaces with DNS labels (k8s-short-name).
	if errs := validation.IsDNS1123Label(atespace); len(errs) > 0 {
		return "", fmt.Errorf("actors.substrate.atespaces maps namespace %q to %q, which is not a valid atespace name: %s", namespace, atespace, strings.Join(errs, "; "))
	}
	return atespace, nil
}

// defaultEgressCredentialHeader is the header a credential goes in when its
// rule names none.
const defaultEgressCredentialHeader = "Authorization"

// GetHeader returns the credential's header name, or its default.
func (c *SubstrateEgressCredential) GetHeader() string {
	return cmp.Or(c.Header, defaultEgressCredentialHeader)
}

// SubstrateSecretKeyRef names a key of a Secret in the workflow's namespace.
//
// See Config.Actors.
type SubstrateSecretKeyRef struct {
	// Name is the Secret's name.
	// Required.
	Name string `json:"name,omitempty"`

	// Key is the key in the Secret.
	// Required.
	Key string `json:"key,omitempty"`

	// Optional must not be true: a rule's credential is never optional.
	Optional *bool `json:"optional,omitempty"`
}

// SubstrateIssuer is the issuer of the JWTs that name actors.
//
// See Config.Actors.
type SubstrateIssuer struct {
	// URL identifies the issuer, for example `https://idp.ate-system.svc`.
	// Required.
	URL string `json:"url,omitempty"`

	// TrustBundle holds the certificate authority of the issuer.
	TrustBundle SubstrateTrustBundle `json:"trustBundle,omitzero"`
}

// SubstrateTrustBundle names the ClusterTrustBundle that holds the issuer's certificate authority.
//
// See Config.Actors.
type SubstrateTrustBundle struct {
	// SignerName is the ClusterTrustBundle signer name, for example `servicedns.podcert.ate.dev/identity`.
	// Required.
	SignerName string `json:"signerName,omitempty"`
}

// ActorLimits sizes actors.
//
// See Config.Actors.
type ActorLimits struct {
	// Default is the size of an actor whose template sets none, key by key.
	// An actor's size is reserved whole on its worker while it runs, unlike a pod's requests and limits, and a suspended actor holds none.
	// Default is 1 CPU and 1Gi of memory.
	Default ActorSize `json:"default,omitzero"`

	// Max is the largest size an actor may ask for.
	// Unset, there is no limit.
	Max ActorSize `json:"max,omitzero"`

	// Namespaces overrides Max, key by key, for the namespaces listed.
	Namespaces map[string]ActorNamespaceLimits `json:"namespaces,omitempty"`
}

// ActorNamespaceLimits are a namespace's own limits.
//
// See Config.Actors.
type ActorNamespaceLimits struct {
	// Max overrides actors.limits.max, key by key, in the namespace.
	Max ActorSize `json:"max,omitzero"`
}

// ActorSize is an actor's CPU and memory.
//
// See Config.Actors.
type ActorSize struct {
	// CPU is the actor's CPU.
	CPU *resource.Quantity `json:"cpu,omitempty"`

	// Memory is the actor's memory.
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// ActorLimit is the size an actor in one namespace gets when its template sets none, and the largest size it may ask for.
type ActorLimit struct {
	// Default is set, key by key.
	Default ActorSize
	// Max may be unset, key by key: no limit.
	Max ActorSize
}

const (
	// DefaultActorsSignedURLLifetime is actors.signedURLLifetime's default.
	DefaultActorsSignedURLLifetime = 6 * time.Hour
	minActorsSignedURLLifetime     = time.Minute
	// MaxActorsSignedURLLifetime is the longest an S3 pre-signed URL
	// (Signature Version 4) may last.
	MaxActorsSignedURLLifetime    = 7 * 24 * time.Hour
	defaultSubstrateCallTimeout   = 10 * time.Second
	maxSubstrateCallTimeout       = time.Minute
	defaultSubstrateClusterDomain = "cluster.local"
)

var (
	defaultActorCPU    = resource.MustParse("1")
	defaultActorMemory = resource.MustParse("1Gi")
)

// GetSignedURLLifetime returns the configured signed URL lifetime or its
// default.
func (c *ActorsConfig) GetSignedURLLifetime() time.Duration {
	if c == nil || c.SignedURLLifetime == nil {
		return DefaultActorsSignedURLLifetime
	}
	return c.SignedURLLifetime.Duration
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
	return cmp.Or(c.ClusterDomain, defaultSubstrateClusterDomain)
}

// For returns the limits of a namespace: its own max laid over Max, key by
// key, and Default with the built-in default sizes where it sets none.
func (l ActorLimits) For(namespace string) ActorLimit {
	out := ActorLimit{Default: l.Default, Max: l.Max}
	if ns, ok := l.Namespaces[namespace]; ok {
		out.Max.CPU = cmp.Or(ns.Max.CPU, out.Max.CPU)
		out.Max.Memory = cmp.Or(ns.Max.Memory, out.Max.Memory)
	}
	out.Default.CPU = cmp.Or(out.Default.CPU, &defaultActorCPU)
	out.Default.Memory = cmp.Or(out.Default.Memory, &defaultActorMemory)
	return out
}

// Size returns the size of an actor in namespace that asks for cpu and
// memory: each one, or the default where it is zero.
func (l ActorLimits) Size(namespace string, cpu, memory resource.Quantity) (resource.Quantity, resource.Quantity) {
	defaults := l.For(namespace).Default
	if cpu.IsZero() {
		cpu = *defaults.CPU
	}
	if memory.IsZero() {
		memory = *defaults.Memory
	}
	return cpu, memory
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
	if l := c.SignedURLLifetime; l != nil && (l.Duration < minActorsSignedURLLifetime || l.Duration > MaxActorsSignedURLLifetime) {
		return fmt.Errorf("actors.signedURLLifetime must be between %s and %s, got %s", minActorsSignedURLLifetime, MaxActorsSignedURLLifetime, l.Duration)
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
	if err := validateWorkerSelector("actors.substrate.workerSelector", c.WorkerSelector, false); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(c.WorkerPools)) {
		path := "actors.substrate.workerPools." + name
		if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
			return fmt.Errorf("actors.substrate.workerPools: %q is not a valid worker pool name: %s", name, strings.Join(errs, "; "))
		}
		pool := c.WorkerPools[name]
		if err := validateWorkerSelector(path+".workerSelector", pool.WorkerSelector, true); err != nil {
			return err
		}
		for _, ns := range pool.Namespaces {
			if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
				return fmt.Errorf("%s.namespaces: %q is not a namespace name: %s", path, ns, strings.Join(errs, "; "))
			}
		}
	}
	for _, ns := range slices.Sorted(maps.Keys(c.Namespaces)) {
		if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
			return fmt.Errorf("actors.substrate.namespaces: %q is not a namespace name: %s", ns, strings.Join(errs, "; "))
		}
		if err := validateWorkerSelector("actors.substrate.namespaces."+ns+".workerSelector", c.Namespaces[ns].WorkerSelector, false); err != nil {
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

// validateWorkerSelector checks the labels of a worker selector, which
// Agent Substrate matches against its worker pools' labels.
func validateWorkerSelector(path string, selector map[string]string, required bool) error {
	if required && len(selector) == 0 {
		return fmt.Errorf("%s is required", path)
	}
	if len(selector) > maxWorkerSelectorLabels {
		return fmt.Errorf("%s: at most %d labels, got %d", path, maxWorkerSelectorLabels, len(selector))
	}
	for _, key := range slices.Sorted(maps.Keys(selector)) {
		if errs := validation.IsQualifiedName(key); len(errs) > 0 {
			return fmt.Errorf("%s: %q is not a label key: %s", path, key, strings.Join(errs, "; "))
		}
		if errs := validation.IsValidLabelValue(selector[key]); len(errs) > 0 {
			return fmt.Errorf("%s.%s: %q is not a label value: %s", path, key, selector[key], strings.Join(errs, "; "))
		}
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
	if namespace != AnyNamespace {
		if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
			return fmt.Errorf("actors.substrate.atespaces: %q is not a namespace name: %s", namespace, strings.Join(errs, "; "))
		}
	}
	path := "actors.substrate.atespaces." + namespace
	if namespace == AnyNamespace {
		path = `actors.substrate.atespaces["*"]`
	}
	if atespace == "" {
		return fmt.Errorf("%s is required", path)
	}
	// {{namespace}} is the only variable. A one-letter namespace stands in
	// for it: a longer one may still give too long a name, which is
	// refused when an actor of that namespace is started.
	name := strings.ReplaceAll(atespace, namespacePlaceholder, "a")
	if strings.Contains(name, "{{") {
		return fmt.Errorf("%s: %q: {{namespace}} is the only variable an atespace may use", path, atespace)
	}
	// Agent Substrate names atespaces with DNS labels (k8s-short-name).
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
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

// Get returns the size's resource name, cpu or memory, or nil if it sets none.
func (s ActorSize) Get(name apiv1.ResourceName) *resource.Quantity {
	switch name {
	case apiv1.ResourceCPU:
		return s.CPU
	case apiv1.ResourceMemory:
		return s.Memory
	}
	return nil
}

// Exceeds reports whether q, an amount of resource name, cpu or memory, is larger than the max, and returns the max.
// A max that is unset is no limit.
func (l ActorLimit) Exceeds(name apiv1.ResourceName, q resource.Quantity) (*resource.Quantity, bool) {
	limit := l.Max.Get(name)
	return limit, limit != nil && q.Cmp(*limit) > 0
}

// validate checks that the default size is within the max.
func (l ActorLimit) validate(path string) error {
	for _, name := range []apiv1.ResourceName{apiv1.ResourceCPU, apiv1.ResourceMemory} {
		q := l.Default.Get(name)
		if limit, over := l.Exceeds(name, *q); over {
			return fmt.Errorf("%s: the default %s (%s) must not exceed the max %s (%s)", path, name, q, name, limit)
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
