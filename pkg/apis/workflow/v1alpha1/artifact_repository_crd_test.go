//go:build !windows

package v1alpha1

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsinternal "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// TestWorkflowArtifactRepositoryCELRules runs the CEL rules of the WorkflowArtifactRepository CRD,
// which the schema validation in TestCRDExamples does not run.
func TestWorkflowArtifactRepositoryCELRules(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	tests := []struct {
		name string
		spec string
		err  string
	}{
		{"empty spec", "{}", ""},

		{"s3 sse-c", "s3: {bucket: b, endpoint: e, encryptionOptions: {enableEncryption: true, serverSideCustomerKeySecret: {name: s, key: k}}}", ""},
		{"s3 sse-c without enableEncryption", "s3: {bucket: b, endpoint: e, encryptionOptions: {serverSideCustomerKeySecret: {name: s, key: k}}}", "serverSideCustomerKeySecret requires enableEncryption"},
		{"s3 sse-c without secret name", "s3: {bucket: b, endpoint: e, encryptionOptions: {enableEncryption: true, serverSideCustomerKeySecret: {key: k}}}", "serverSideCustomerKeySecret requires a name and key"},
		{"s3 sse-c with empty key", "s3: {bucket: b, endpoint: e, encryptionOptions: {enableEncryption: true, serverSideCustomerKeySecret: {name: s, key: ''}}}", "serverSideCustomerKeySecret requires a name and key"},

		{"artifactory", "artifactory: {repoURL: u, usernameSecret: {name: s, key: u}, passwordSecret: {name: s, key: p}}", ""},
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
		{"hdfs without user", "hdfs: {addresses: [nn:8020]}", "hdfsUser is required unless krbCCacheSecret or krbKeytabSecret is set"},
		{"hdfs with empty user", "hdfs: {addresses: [nn:8020], hdfsUser: ''}", "hdfsUser is required unless krbCCacheSecret or krbKeytabSecret is set"},

		{"plugin", "plugin: {name: my-plugin, configuration: c}", ""},
		{"plugin with empty name", "plugin: {name: '', configuration: c}", "name is required"},
	}
	for _, dir := range []string{"full", "minimal"} {
		t.Run(dir, func(t *testing.T) {
			crds, err := loadCRDs(ctx, filepath.Join(repoRoot, "manifests", "base", "crds", dir))
			require.NoError(t, err)
			crd := crds["workflowartifactrepositories.argoproj.io"]
			require.NotNil(t, crd)
			internalSchema := &apiextensionsinternal.JSONSchemaProps{}
			require.NoError(t, apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, internalSchema, nil))
			structural, err := schema.NewStructural(internalSchema)
			require.NoError(t, err)
			// 1000000 and 10000000 are the API server's per call limit and per request budget.
			validator := cel.NewValidator(structural, true, 1000000)
			require.NotNil(t, validator)
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					var spec any
					require.NoError(t, yaml.Unmarshal([]byte(tt.spec), &spec))
					obj := map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "WorkflowArtifactRepository", "metadata": map[string]any{"name": "r"}, "spec": spec}
					defaulting.Default(obj, structural)
					errs, _ := validator.Validate(ctx, field.NewPath(""), structural, obj, nil, 10000000)
					if tt.err == "" {
						assert.Empty(t, errs)
					} else {
						require.Len(t, errs, 1)
						assert.Contains(t, errs[0].Error(), tt.err)
					}
				})
			}
		})
	}
}
