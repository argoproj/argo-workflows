package substrate

import (
	"fmt"
	"strings"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
)

const (
	// egressPolicyName is the name of an actor's only egress policy.
	egressPolicyName = "default"
	// actorJWTSeconds is the lifetime of the actor JWTs the gateway injects:
	// the shortest Substrate allows.
	actorJWTSeconds = 300
)

// egressRules turns the network a Start asks for, followed by
// actors.substrate.egress, into Substrate egress rules:
//   - argo-agent: an http rule whose requests the gateway gives an actor JWT
//     for the network's agent audience;
//   - each store: a tls_passthrough rule, or an http rule for a store that
//     is not TLS, written once for a repeated store, and none for a TLS
//     store that an actors.substrate.egress rule already lets actors reach;
//   - each host in actors.substrate.egress: an https rule on port 443, whose
//     requests the gateway gives the rule's credential, if any, from a Secret
//     in namespace, the workflow's.
//
// Any other endpoint that an actors.substrate.egress rule decides is
// refused: Substrate lets only one rule decide a host and port.
func egressRules(network actors.Network, admin *config.SubstrateConfig, namespace string) ([]*ateapi.EgressRule, error) {
	agent, err := endpointRule(network.Agent, admin)
	if err != nil {
		return nil, fmt.Errorf("argo-agent: %w", err)
	}
	if network.AgentAudience == "" {
		return nil, fmt.Errorf("argo-agent %s: no token audience", network.Agent.Host)
	}
	if network.Agent.TLS {
		return nil, fmt.Errorf("argo-agent %s: an actor JWT cannot be added to a TLS connection", network.Agent.Host)
	}
	agent.Http.Effects = &ateapi.HttpRuleEffects{ReplaceHeaders: []*ateapi.CredentialHeader{actorJWTHeader(network.AgentAudience)}}
	out := []*ateapi.EgressRule{agent}
	seen := map[actors.Endpoint]bool{}
	for _, store := range network.Stores {
		store.Host = strings.ToLower(store.Host)
		if seen[store] {
			continue
		}
		seen[store] = true
		if store.TLS && admin.EgressRuleFor(store.Host, store.Port) != nil {
			continue
		}
		r, err := endpointRule(store, admin)
		if err != nil {
			return nil, fmt.Errorf("artifact store: %w", err)
		}
		out = append(out, r)
	}
	for _, rule := range admin.Egress {
		out = append(out, adminEgressRule(rule, namespace))
	}
	return out, nil
}

// adminEgressRule is the https rule for an actors.substrate.egress host.
func adminEgressRule(rule config.SubstrateEgressRule, namespace string) *ateapi.EgressRule {
	r := &ateapi.HttpsRule{
		Hostnames: []string{rule.Host},
		Ports:     &ateapi.Ports{Numbers: []int32{config.AdminEgressPort}},
	}
	if c := rule.Credential; c != nil {
		r.Effects = &ateapi.HttpRuleEffects{ReplaceHeaders: []*ateapi.CredentialHeader{{
			Header:        c.GetHeader(),
			Prefix:        c.Prefix,
			CredentialUri: secretURI(namespace, c.SecretKeyRef),
		}}}
	}
	return &ateapi.EgressRule{Https: r}
}

// secretURI addresses a Secret key for Substrate's Kubernetes credential
// provider (provider class k8s.io, in the local cluster, default).
func secretURI(namespace string, ref config.SubstrateSecretKeyRef) string {
	return fmt.Sprintf("ate-secret://k8s.io/default/%s/%s/%s", namespace, ref.Name, ref.Key)
}

// endpointRule is the rule that lets an actor reach e: tls_passthrough for
// TLS, else http.
func endpointRule(e actors.Endpoint, admin *config.SubstrateConfig) (*ateapi.EgressRule, error) {
	if e.Host == "" {
		return nil, fmt.Errorf("no host")
	}
	if e.Port < 1 || e.Port > 65535 {
		return nil, fmt.Errorf("%s: port must be between 1 and 65535, got %d", e.Host, e.Port)
	}
	if admin.EgressRuleFor(e.Host, e.Port) != nil {
		return nil, fmt.Errorf("%s:%d conflicts with actors.substrate.egress", e.Host, e.Port)
	}
	hosts := []string{strings.ToLower(e.Host)}
	ports := &ateapi.Ports{Numbers: []int32{e.Port}}
	if e.TLS {
		return &ateapi.EgressRule{TlsPassthrough: &ateapi.TlsPassthroughRule{Hostnames: hosts, Ports: ports}}, nil
	}
	return &ateapi.EgressRule{Http: &ateapi.HttpRule{Hostnames: hosts, Ports: ports}}, nil
}

// actorJWTHeader makes the gateway replace a request's Authorization header
// with a bearer JWT naming the actor, for audience.
func actorJWTHeader(audience string) *ateapi.CredentialHeader {
	return &ateapi.CredentialHeader{
		Header:   "Authorization",
		Prefix:   "Bearer ",
		ActorJwt: &ateapi.ActorJwtSource{Audiences: []string{audience}, ExpirationSeconds: actorJWTSeconds},
	}
}
