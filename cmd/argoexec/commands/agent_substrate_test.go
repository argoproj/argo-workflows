package commands

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/fakesubstrate"
)

// TestAgentTakesSubstrateArgs checks that `argoexec agent main` takes every
// argument the Agent Substrate runtime gives argo-agent, as the runtime
// means it: the audience it reports, and a trust bundle in a volume it
// mounts.
func TestAgentTakesSubstrateArgs(t *testing.T) {
	caFile, _ := fakesubstrate.WriteCert(t, "localhost")
	cfg := &config.ActorsConfig{Substrate: &config.SubstrateConfig{
		Address:   "api.ate-system.svc:443",
		CAFile:    caFile,
		TokenFile: "/var/run/secrets/ate/token",
		Issuer: config.SubstrateIssuer{
			URL:         "https://idp.ate-system.svc",
			TrustBundle: config.SubstrateTrustBundle{SignerName: "servicedns.podcert.ate.dev/identity"},
		},
		ExecutorImage: "quay.io/argoproj/argoexec:v4.2.0@sha256:" + strings.Repeat("a", 64),
	}}
	rt, err := substrate.New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })
	setup := rt.Agent("uid-1")

	cmd := NewAgentMainCommand()
	require.NoError(t, cmd.ParseFlags(setup.Args))
	flag := func(name string) string {
		value, err := cmd.Flags().GetString(name)
		require.NoError(t, err)
		return value
	}
	assert.Equal(t, setup.Audience, flag("actor-audience"))
	assert.Equal(t, cfg.Substrate.Issuer.URL, flag("actor-issuer-url"))
	bundle := flag("actor-trust-bundle")
	assert.True(t, slices.ContainsFunc(setup.VolumeMounts, func(m corev1.VolumeMount) bool {
		return strings.HasPrefix(bundle, m.MountPath+"/")
	}), "trust bundle %s is in no mounted volume", bundle)
}
