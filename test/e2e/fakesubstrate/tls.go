package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// serviceName is the Service whose DNS names the certificate is for, and
	// tlsSecret the Secret it and its CA are kept in.
	serviceName = "fake-substrate"
	tlsSecret   = "fake-substrate-tls"
	// trustBundle is the ClusterTrustBundle of the CA, which argo-agent
	// trusts the issuer with, and trustBundleSigner its signer.
	trustBundle       = "fake.ate.dev:issuer:e2e"
	trustBundleSigner = "fake.ate.dev/issuer"
	// The keys of the TLS Secret. The workflow controller mounts ca.crt.
	secretCA   = "ca.crt"
	secretCert = "tls.crt"
	secretKey  = "tls.key"
	// trustBundleLabel, set to trustBundleLive, marks a ClusterTrustBundle
	// in use, as argo-agent selects them.
	trustBundleLabel = "podcert.ate.dev/canarying"
	trustBundleLive  = "live"
	// certValidity is how long a generated certificate is valid for, and
	// certMinValidity how long one must still be valid for to be kept.
	certValidity    = 365 * 24 * time.Hour
	certMinValidity = 24 * time.Hour
)

// serverCertificate is the TLS certificate of the control API and the
// issuer, for the DNS names of the Service serviceName in namespace. It is
// the one kept in the Secret tlsSecret while that is valid, so a restarted
// fake keeps the CA the workflow controller read at its start. Otherwise it
// is a new one, signed by a new CA, written to the Secret. Either way, the
// ClusterTrustBundle trustBundle is made to hold the CA, for argo-agent.
func serverCertificate(ctx context.Context, kube kubernetes.Interface, namespace string, now time.Time) (tls.Certificate, error) {
	dnsNames := serviceDNSNames(serviceName, namespace)
	secrets := kube.CoreV1().Secrets(namespace)
	secret, err := secrets.Get(ctx, tlsSecret, metav1.GetOptions{})
	missing := apierr.IsNotFound(err)
	if missing {
		secret = &apiv1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tlsSecret}, Type: apiv1.SecretTypeOpaque}
	} else if err != nil {
		return tls.Certificate{}, err
	}
	cert, err := keptCertificate(secret.Data, dnsNames, now)
	if err != nil {
		log.Printf("generating a new CA and TLS certificate: the Secret %s has none to keep: %v", tlsSecret, err)
		secret.Data, err = newCertificate(dnsNames, now)
		if err != nil {
			return tls.Certificate{}, err
		}
		if missing {
			_, err = secrets.Create(ctx, secret, metav1.CreateOptions{})
		} else {
			_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
		}
		if err != nil {
			return tls.Certificate{}, err
		}
		if cert, err = tls.X509KeyPair(secret.Data[secretCert], secret.Data[secretKey]); err != nil {
			return tls.Certificate{}, err
		}
	}
	if err := ensureTrustBundle(ctx, kube, secret.Data[secretCA]); err != nil {
		return tls.Certificate{}, fmt.Errorf("ClusterTrustBundle %s: %w", trustBundle, err)
	}
	return cert, nil
}

// serviceDNSNames are the DNS names of Service service in namespace.
func serviceDNSNames(service, namespace string) []string {
	return []string{
		service,
		service + "." + namespace,
		service + "." + namespace + ".svc",
		service + "." + namespace + ".svc.cluster.local",
	}
}

// keptCertificate is the certificate in a TLS Secret's data, if its CA
// verifies it for every DNS name until at least certMinValidity from now.
func keptCertificate(data map[string][]byte, dnsNames []string, now time.Time) (tls.Certificate, error) {
	cert, err := tls.X509KeyPair(data[secretCert], data[secretKey])
	if err != nil {
		return tls.Certificate{}, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(data[secretCA]) {
		return tls.Certificate{}, fmt.Errorf("no CA certificate in %s", secretCA)
	}
	for _, name := range dnsNames {
		if _, err := cert.Leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: roots, CurrentTime: now.Add(certMinValidity)}); err != nil {
			return tls.Certificate{}, err
		}
	}
	return cert, nil
}

// newCertificate is the data of a TLS Secret with a new P-256 server
// certificate for dnsNames, and the new CA that signed it, whose key is not
// kept.
func newCertificate(dnsNames []string, now time.Time) (map[string][]byte, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTemplate, err := certTemplate(now)
	if err != nil {
		return nil, err
	}
	caTemplate.Subject = pkix.Name{CommonName: "argo-e2e-fake-substrate-ca"}
	caTemplate.IsCA = true
	caTemplate.BasicConstraintsValid = true
	caTemplate.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template, err := certTemplate(now)
	if err != nil {
		return nil, err
	}
	template.Subject = pkix.Name{CommonName: dnsNames[len(dnsNames)-1]}
	template.DNSNames = dnsNames
	template.KeyUsage = x509.KeyUsageDigitalSignature
	template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{
		secretCA:   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		secretCert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		secretKey:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	}, nil
}

// certTemplate is a certificate with a random serial number, valid from an
// hour before now, against clock skew, for certValidity.
func certTemplate(now time.Time) (*x509.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	return &x509.Certificate{SerialNumber: serial, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(certValidity)}, nil
}

// ensureTrustBundle makes the ClusterTrustBundle trustBundle, of signer
// trustBundleSigner and labelled live, hold the CA caPEM.
func ensureTrustBundle(ctx context.Context, kube kubernetes.Interface, caPEM []byte) error {
	bundles := kube.CertificatesV1().ClusterTrustBundles()
	bundle, err := bundles.Get(ctx, trustBundle, metav1.GetOptions{})
	if apierr.IsNotFound(err) {
		_, err = bundles.Create(ctx, &certificatesv1.ClusterTrustBundle{
			ObjectMeta: metav1.ObjectMeta{Name: trustBundle, Labels: map[string]string{trustBundleLabel: trustBundleLive}},
			Spec:       certificatesv1.ClusterTrustBundleSpec{SignerName: trustBundleSigner, TrustBundle: string(caPEM)},
		}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if bundle.Spec.TrustBundle == string(caPEM) && bundle.Labels[trustBundleLabel] == trustBundleLive {
		return nil
	}
	if bundle.Labels == nil {
		bundle.Labels = map[string]string{}
	}
	bundle.Labels[trustBundleLabel] = trustBundleLive
	bundle.Spec.TrustBundle = string(caPEM)
	_, err = bundles.Update(ctx, bundle, metav1.UpdateOptions{})
	return err
}
