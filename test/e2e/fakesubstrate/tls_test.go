package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// The fake generates its certificate and CA at its first start, keeps them
// across restarts, puts the CA back in the trust bundle, and generates new
// ones once they are about to expire.
func TestServerCertificate(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	kube := kubefake.NewClientset()
	now := time.Now()
	secrets := kube.CoreV1().Secrets("argo")
	bundles := kube.CertificatesV1().ClusterTrustBundles()

	cert, err := serverCertificate(ctx, kube, "argo", now)
	require.NoError(t, err)
	secret, err := secrets.Get(ctx, "fake-substrate-tls", metav1.GetOptions{})
	require.NoError(t, err)
	ca := string(secret.Data[secretCA])
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(secret.Data[secretCA]))
	for _, name := range []string{"fake-substrate", "fake-substrate.argo", "fake-substrate.argo.svc", "fake-substrate.argo.svc.cluster.local"} {
		_, err = cert.Leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: roots})
		require.NoError(t, err, name)
	}
	assert.Equal(t, elliptic.P256(), cert.Leaf.PublicKey.(*ecdsa.PublicKey).Curve)
	assert.WithinDuration(t, now.Add(certValidity), cert.Leaf.NotAfter, 2*time.Hour)
	caBlock, _ := pem.Decode(secret.Data[secretCA])
	require.NotNil(t, caBlock)
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	require.NoError(t, err)
	assert.True(t, caCert.IsCA, "ca.crt holds the CA, not the server certificate")
	require.NoError(t, cert.Leaf.CheckSignatureFrom(caCert), "the CA signed the server certificate")
	bundle, err := bundles.Get(ctx, "fake.ate.dev:issuer:e2e", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "fake.ate.dev/issuer", bundle.Spec.SignerName)
	assert.Equal(t, ca, bundle.Spec.TrustBundle)
	assert.Equal(t, map[string]string{trustBundleLabel: trustBundleLive}, bundle.Labels)

	// A restart keeps them, and puts the CA back in the trust bundle.
	bundle.Spec.TrustBundle = "stale"
	_, err = bundles.Update(ctx, bundle, metav1.UpdateOptions{})
	require.NoError(t, err)
	kept, err := serverCertificate(ctx, kube, "argo", now.Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, cert.Certificate, kept.Certificate)
	bundle, err = bundles.Get(ctx, "fake.ate.dev:issuer:e2e", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, ca, bundle.Spec.TrustBundle)

	// Close to their expiry, new ones replace them.
	renewed, err := serverCertificate(ctx, kube, "argo", now.Add(certValidity-time.Hour))
	require.NoError(t, err)
	assert.NotEqual(t, cert.Certificate, renewed.Certificate)
	secret, err = secrets.Get(ctx, "fake-substrate-tls", metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotEqual(t, ca, string(secret.Data[secretCA]))
	bundle, err = bundles.Get(ctx, "fake.ate.dev:issuer:e2e", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, string(secret.Data[secretCA]), bundle.Spec.TrustBundle)
}
