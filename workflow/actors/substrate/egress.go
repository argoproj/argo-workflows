package substrate

import (
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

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

// egressRules turns the rules a Start asks for, followed by the admin's
// rules for the namespace, into Substrate egress rules, dropping exact
// repeats. A requested rule for an admin rule's host and port is refused:
// Substrate lets only one rule decide a host and port.
func egressRules(rules []actors.EgressRule, admin []config.SubstrateEgressRule, namespace string) ([]*ateapi.EgressRule, error) {
	var out []*ateapi.EgressRule
	for _, rule := range rules {
		if rule.Port == adminEgressPort && slices.ContainsFunc(admin, func(a config.SubstrateEgressRule) bool { return strings.EqualFold(a.Host, rule.Host) }) {
			return nil, fmt.Errorf("egress rule for %s:%d conflicts with actors.substrate.egress", rule.Host, rule.Port)
		}
		r, err := egressRule(rule)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(out, func(o *ateapi.EgressRule) bool { return proto.Equal(o, r) }) {
			out = append(out, r)
		}
	}
	for _, rule := range admin {
		out = append(out, adminEgressRule(rule, namespace))
	}
	return out, nil
}

// adminEgressPort is the port of every admin egress rule.
const adminEgressPort = 443

// adminEgressRule is an https rule for an admin-configured host. A
// credential comes from the Secret in the workflow's namespace: Substrate's
// Kubernetes credential provider reads it, so it never enters the actor.
func adminEgressRule(rule config.SubstrateEgressRule, namespace string) *ateapi.EgressRule {
	r := &ateapi.HttpsRule{Hostnames: []string{rule.Host}, Ports: &ateapi.Ports{Numbers: []int32{adminEgressPort}}}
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
// provider (provider class k8s.io, provider name default).
func secretURI(namespace string, ref config.SubstrateSecretKeyRef) string {
	return fmt.Sprintf("ate-secret://k8s.io/default/%s/%s/%s", namespace, ref.Name, ref.Key)
}

func egressRule(rule actors.EgressRule) (*ateapi.EgressRule, error) {
	if rule.Host == "" {
		return nil, fmt.Errorf("egress rule has no host")
	}
	if rule.Port < 1 || rule.Port > 65535 {
		return nil, fmt.Errorf("egress rule for %s: port must be between 1 and 65535, got %d", rule.Host, rule.Port)
	}
	hosts := []string{strings.ToLower(rule.Host)}
	ports := &ateapi.Ports{Numbers: []int32{rule.Port}}
	switch rule.Mode {
	case actors.EgressHTTP:
		r := &ateapi.HttpRule{Hostnames: hosts, Ports: ports}
		if rule.JWTAudience != "" {
			r.Effects = &ateapi.HttpRuleEffects{ReplaceHeaders: []*ateapi.CredentialHeader{actorJWTHeader(rule.JWTAudience)}}
		}
		return &ateapi.EgressRule{Http: r}, nil
	case actors.EgressTLSPassthrough:
		if rule.JWTAudience != "" {
			return nil, fmt.Errorf("egress rule for %s: a %s rule cannot carry an actor JWT", rule.Host, rule.Mode)
		}
		return &ateapi.EgressRule{TlsPassthrough: &ateapi.TlsPassthroughRule{Hostnames: hosts, Ports: ports}}, nil
	default:
		return nil, fmt.Errorf("egress rule for %s: unknown mode %q", rule.Host, rule.Mode)
	}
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
