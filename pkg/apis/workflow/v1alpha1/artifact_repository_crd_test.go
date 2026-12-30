//go:build !windows

package v1alpha1

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// TestWorkflowArtifactRepositoryCELRules checks every CEL rule of the WorkflowArtifactRepository CRD,
// each with a repository that it accepts and one that it rejects.
// The full and minimal CRDs of this kind are identical, so the full one is enough.
func TestWorkflowArtifactRepositoryCELRules(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	tests := []struct {
		name string
		spec string
		err  string
	}{
		{"empty spec", "{}", ""},

		{"s3", "s3: {bucket: b, endpoint: e, accessKeySecret: {name: s, key: a}, secretKeySecret: {name: s, key: k}}", ""},
		{"s3 without bucket", "s3: {endpoint: e}", "bucket and endpoint are required"},
		{"s3 with empty bucket", "s3: {bucket: '', endpoint: e}", "bucket and endpoint are required"},
		{"s3 without endpoint", "s3: {bucket: b}", "bucket and endpoint are required"},
		{"s3 with empty endpoint", "s3: {bucket: b, endpoint: ''}", "bucket and endpoint are required"},
		{"s3 accessKeySecret without secretKeySecret", "s3: {bucket: b, endpoint: e, accessKeySecret: {name: s, key: a}}", "secretKeySecret with a name is required with accessKeySecret"},
		{"s3 accessKeySecret with unnamed secretKeySecret", "s3: {bucket: b, endpoint: e, accessKeySecret: {name: s, key: a}, secretKeySecret: {key: k}}", "secretKeySecret with a name is required with accessKeySecret"},
		{"s3 sessionTokenSecret without accessKeySecret", "s3: {bucket: b, endpoint: e, sessionTokenSecret: {name: s, key: t}}", ""},
		{"s3 sse-c", "s3: {bucket: b, endpoint: e, encryptionOptions: {enableEncryption: true, serverSideCustomerKeySecret: {name: s, key: k}}}", ""},
		{"s3 sse-c with kmsKeyId", "s3: {bucket: b, endpoint: e, encryptionOptions: {enableEncryption: true, kmsKeyId: id, serverSideCustomerKeySecret: {name: s, key: k}}}", "serverSideCustomerKeySecret and kmsKeyId cannot be set together"},
		{"s3 sse-c with insecure", "s3: {bucket: b, endpoint: e, insecure: true, encryptionOptions: {enableEncryption: true, serverSideCustomerKeySecret: {name: s, key: k}}}", "serverSideCustomerKeySecret requires TLS, so insecure cannot be true"},
		{"s3 kmsKeyId without enableEncryption", "s3: {bucket: b, endpoint: e, encryptionOptions: {kmsKeyId: id}}", ""},
		{"s3 sse-c without enableEncryption", "s3: {bucket: b, endpoint: e, encryptionOptions: {serverSideCustomerKeySecret: {name: s, key: k}}}", "serverSideCustomerKeySecret requires enableEncryption"},
		{"s3 sse-c without secret name", "s3: {bucket: b, endpoint: e, encryptionOptions: {enableEncryption: true, serverSideCustomerKeySecret: {key: k}}}", "serverSideCustomerKeySecret requires a name and key"},
		{"s3 sse-c with empty key", "s3: {bucket: b, endpoint: e, encryptionOptions: {enableEncryption: true, serverSideCustomerKeySecret: {name: s, key: ''}}}", "serverSideCustomerKeySecret requires a name and key"},

		{"oss", "oss: {bucket: b, endpoint: e, accessKeySecret: {name: s, key: a}, secretKeySecret: {name: s, key: k}}", ""},
		{"oss with sdk creds", "oss: {bucket: b, endpoint: e, useSDKCreds: true, accessKeySecret: {name: s, key: a}}", ""},
		{"oss without bucket", "oss: {endpoint: e}", "bucket and endpoint are required"},
		{"oss with empty endpoint", "oss: {bucket: b, endpoint: ''}", "bucket and endpoint are required"},
		{"oss accessKeySecret without secretKeySecret", "oss: {bucket: b, endpoint: e, accessKeySecret: {name: s, key: a}}", "secretKeySecret with a name is required with accessKeySecret unless useSDKCreds is true"},
		{"oss accessKeySecret with unnamed secretKeySecret", "oss: {bucket: b, endpoint: e, accessKeySecret: {name: s, key: a}, secretKeySecret: {key: k}}", "secretKeySecret with a name is required with accessKeySecret unless useSDKCreds is true"},

		{"gcs", "gcs: {bucket: b}", ""},
		{"gcs without bucket", "gcs: {}", "bucket is required"},
		{"gcs with empty bucket", "gcs: {bucket: ''}", "bucket is required"},

		{"artifactory", "artifactory: {repoURL: u, usernameSecret: {name: s, key: u}, passwordSecret: {name: s, key: p}}", ""},
		{"artifactory without repoURL", "artifactory: {usernameSecret: {name: s, key: u}, passwordSecret: {name: s, key: p}}", "repoURL is required"},
		{"artifactory with empty repoURL", "artifactory: {repoURL: '', usernameSecret: {name: s, key: u}, passwordSecret: {name: s, key: p}}", "repoURL is required"},
		{"artifactory username without name", "artifactory: {repoURL: u, usernameSecret: {key: u}, passwordSecret: {name: s, key: p}}", "usernameSecret and passwordSecret with a name and key are required"},
		{"artifactory password with empty key", "artifactory: {repoURL: u, usernameSecret: {name: s, key: u}, passwordSecret: {name: s, key: ''}}", "usernameSecret and passwordSecret with a name and key are required"},

		{"azure with account key", "azure: {endpoint: e, container: c, accountKeySecret: {name: s, key: k}}", ""},
		{"azure with sdk creds", "azure: {endpoint: e, container: c, useSDKCreds: true}", ""},
		{"azure with empty endpoint", "azure: {endpoint: '', container: c, useSDKCreds: true}", "endpoint and container are required"},
		{"azure with empty container", "azure: {endpoint: e, container: '', useSDKCreds: true}", "endpoint and container are required"},
		{"azure without credentials", "azure: {endpoint: e, container: c}", "accountKeySecret with a name and key is required unless useSDKCreds is true"},
		{"azure account key without name", "azure: {endpoint: e, container: c, accountKeySecret: {key: k}}", "accountKeySecret with a name and key is required unless useSDKCreds is true"},

		{"hdfs with user", "hdfs: {addresses: [nn:8020], hdfsUser: u}", ""},
		{"hdfs with ccache", "hdfs: {addresses: [nn:8020], krbCCacheSecret: {name: s, key: k}, krbConfigConfigMap: {name: c, key: k}, krbServicePrincipalName: p}", ""},
		{"hdfs with keytab", "hdfs: {addresses: [nn:8020], krbKeytabSecret: {name: s, key: k}, krbConfigConfigMap: {name: c, key: k}, krbServicePrincipalName: p, krbUsername: u, krbRealm: r}", ""},
		{"hdfs without addresses", "hdfs: {hdfsUser: u}", "addresses is required"},
		{"hdfs with empty addresses", "hdfs: {addresses: [], hdfsUser: u}", "addresses is required"},
		{"hdfs keytab without krbConfigConfigMap", "hdfs: {addresses: [nn:8020], krbKeytabSecret: {name: s, key: k}, krbServicePrincipalName: p, krbUsername: u, krbRealm: r}", "krbConfigConfigMap, krbServicePrincipalName, krbUsername and krbRealm are required with krbKeytabSecret"},
		{"hdfs keytab without krbServicePrincipalName", "hdfs: {addresses: [nn:8020], krbKeytabSecret: {name: s, key: k}, krbConfigConfigMap: {name: c, key: k}, krbUsername: u, krbRealm: r}", "krbConfigConfigMap, krbServicePrincipalName, krbUsername and krbRealm are required with krbKeytabSecret"},
		{"hdfs keytab without krbUsername", "hdfs: {addresses: [nn:8020], krbKeytabSecret: {name: s, key: k}, krbConfigConfigMap: {name: c, key: k}, krbServicePrincipalName: p, krbRealm: r}", "krbConfigConfigMap, krbServicePrincipalName, krbUsername and krbRealm are required with krbKeytabSecret"},
		{"hdfs keytab without krbRealm", "hdfs: {addresses: [nn:8020], krbKeytabSecret: {name: s, key: k}, krbConfigConfigMap: {name: c, key: k}, krbServicePrincipalName: p, krbUsername: u}", "krbConfigConfigMap, krbServicePrincipalName, krbUsername and krbRealm are required with krbKeytabSecret"},
		{"hdfs ccache without krbConfigConfigMap", "hdfs: {addresses: [nn:8020], krbCCacheSecret: {name: s, key: k}, krbServicePrincipalName: p}", "krbConfigConfigMap and krbServicePrincipalName are required with krbCCacheSecret"},
		{"hdfs ccache without krbServicePrincipalName", "hdfs: {addresses: [nn:8020], krbCCacheSecret: {name: s, key: k}, krbConfigConfigMap: {name: c, key: k}}", "krbConfigConfigMap and krbServicePrincipalName are required with krbCCacheSecret"},
		{"hdfs without user", "hdfs: {addresses: [nn:8020]}", "hdfsUser is required unless krbCCacheSecret or krbKeytabSecret is set"},
		{"hdfs with empty user", "hdfs: {addresses: [nn:8020], hdfsUser: ''}", "hdfsUser is required unless krbCCacheSecret or krbKeytabSecret is set"},

		{"plugin", "plugin: {name: my-plugin, configuration: c}", ""},
		{"plugin with empty name", "plugin: {name: '', configuration: c}", "name is required"},
	}
	crds, err := loadCRDs(ctx, filepath.Join(repoRoot, "manifests", "base", "crds", "full"))
	require.NoError(t, err)
	crd := crds["workflowartifactrepositories.argoproj.io"]
	require.NotNil(t, crd)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var spec any
			require.NoError(t, yaml.Unmarshal([]byte(tt.spec), &spec))
			repo := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "WorkflowArtifactRepository",
				"metadata":   map[string]any{"name": "r"},
				"spec":       spec,
			}}
			err := validateResourceAgainstCRD(ctx, repo, crd)
			if tt.err == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.err)
			}
		})
	}
}
