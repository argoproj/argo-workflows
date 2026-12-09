package substrate

import (
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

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

// egressRules turns the rules a Start asks for into Substrate egress rules,
// dropping exact repeats.
func egressRules(rules []actors.EgressRule) ([]*ateapi.EgressRule, error) {
	var out []*ateapi.EgressRule
	for _, rule := range rules {
		r, err := egressRule(rule)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(out, func(o *ateapi.EgressRule) bool { return proto.Equal(o, r) }) {
			out = append(out, r)
		}
	}
	return out, nil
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
