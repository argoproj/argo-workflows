package actors

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

func TestS3EndpointRewritten(t *testing.T) {
	for _, tc := range []struct {
		endpoint, region string
		// want is the error, empty when the endpoint is kept.
		want string
	}{
		{"minio.argo.svc.cluster.local:9000", "", ""},
		{"storage.googleapis.com", "", ""},
		{"s3.eu-west-1.amazonaws.com", "", ""},
		{"s3.eu-west-1.amazonaws.com", "eu-west-1", ""},
		{"s3.eu-west-1.amazonaws.com:443", "eu-west-1", ""},
		{"s3-fips.us-east-1.amazonaws.com", "us-east-1", ""},
		{"s3-fips.dualstack.us-east-1.amazonaws.com", "us-east-1", ""},
		{"bucket.vpce-1a2b3c4d-5e6f.s3.us-east-1.vpce.amazonaws.com", "us-east-1", ""},
		{"s3.amazonaws.com", "", "actor steps need a regional S3 endpoint, s3.<region>.amazonaws.com, not s3.amazonaws.com"},
		{"s3.amazonaws.com", "eu-west-1", "actor steps need a regional S3 endpoint, s3.eu-west-1.amazonaws.com, not s3.amazonaws.com"},
		{"s3-external-1.amazonaws.com", "", "actor steps need a regional S3 endpoint, s3.<region>.amazonaws.com, not s3-external-1.amazonaws.com"},
		{"s3-eu-west-1.amazonaws.com", "", "actor steps need a regional S3 endpoint, s3.eu-west-1.amazonaws.com, not s3-eu-west-1.amazonaws.com"},
		{"s3.dualstack.eu-west-1.amazonaws.com", "eu-west-1", "actor steps need a regional S3 endpoint, s3.eu-west-1.amazonaws.com, not s3.dualstack.eu-west-1.amazonaws.com"},
		{"s3express-control.us-east-1.amazonaws.com", "us-east-1", ""},
		{"s3.cn-north-1.amazonaws.com.cn", "cn-north-1", ""},
		{"s3express-use1-az4.us-east-1.amazonaws.com", "us-east-1", "actor steps need a regional S3 endpoint, s3.us-east-1.amazonaws.com, not s3express-use1-az4.us-east-1.amazonaws.com"},
		{"s3.eu-west-1.amazonaws.com", "us-east-1", "actor steps need a regional S3 endpoint, s3.us-east-1.amazonaws.com, not s3.eu-west-1.amazonaws.com"},
	} {
		t.Run(tc.endpoint+"/"+tc.region, func(t *testing.T) {
			err := S3EndpointRewritten(wfv1.S3Bucket{Endpoint: tc.endpoint, Region: tc.region, Bucket: "my-bucket"})
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.want)
		})
	}
}

func TestS3EgressRule(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bucket wfv1.S3Bucket
		want   EgressRule
	}{
		{"secure", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com", Bucket: "b"}, EgressRule{Host: "s3.eu-west-1.amazonaws.com", Port: 443, Mode: EgressTLSPassthrough}},
		{"virtual-hosted", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com", Bucket: "b", AddressingStyle: "virtual-hosted"}, EgressRule{Host: "b.s3.eu-west-1.amazonaws.com", Port: 443, Mode: EgressTLSPassthrough}},
		{"insecure", wfv1.S3Bucket{Endpoint: "minio:9000", Bucket: "b", Insecure: new(true)}, EgressRule{Host: "minio", Port: 9000, Mode: EgressHTTP}},
		{"insecure, default port", wfv1.S3Bucket{Endpoint: "minio", Bucket: "b", Insecure: new(true)}, EgressRule{Host: "minio", Port: 80, Mode: EgressHTTP}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, S3EgressRule(tc.bucket))
		})
	}
}

// A store on a host in actors.substrate.egress needs no rule of its own, and
// is refused if its signed URLs can't work through the admin's rule.
func TestS3StoreEgress(t *testing.T) {
	admin := &config.SubstrateConfig{Egress: []config.SubstrateEgressRule{
		{Host: "s3.example.com"},
		{Host: "b.s3.example.com"},
		{Host: "api-key.example.com", Credential: &config.SubstrateEgressCredential{Header: "x-api-key"}},
		{Host: "auth.example.com", Credential: &config.SubstrateEgressCredential{}},
	}}
	for _, tc := range []struct {
		name    string
		bucket  wfv1.S3Bucket
		admin   *config.SubstrateConfig
		wantOwn bool
		wantErr string
	}{
		{"no configuration", wfv1.S3Bucket{Endpoint: "s3.example.com"}, nil, true, ""},
		{"another host", wfv1.S3Bucket{Endpoint: "minio.example.com"}, admin, true, ""},
		{"another port", wfv1.S3Bucket{Endpoint: "s3.example.com:9000"}, admin, true, ""},
		{"another bucket's host", wfv1.S3Bucket{Endpoint: "s3.example.com", Bucket: "c", AddressingStyle: "virtual-hosted"}, admin, true, ""},
		{"the admin's host", wfv1.S3Bucket{Endpoint: "S3.example.com:443"}, admin, false, ""},
		{"the bucket's host", wfv1.S3Bucket{Endpoint: "s3.example.com", Bucket: "b", AddressingStyle: "virtual-hosted"}, admin, false, ""},
		{"credential in another header", wfv1.S3Bucket{Endpoint: "api-key.example.com"}, admin, false, ""},
		{"credential in Authorization", wfv1.S3Bucket{Endpoint: "auth.example.com"}, admin, false, "the actors.substrate.egress rule for auth.example.com puts a credential in the Authorization header"},
		{"insecure", wfv1.S3Bucket{Endpoint: "s3.example.com:443", Insecure: new(true)}, admin, false, "only over HTTPS"},
		{"an AWS endpoint", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com:443"}, admin, true, ""},
		{"an AWS endpoint over plain HTTP", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com:80", Insecure: new(true)}, admin, true, ""},
		{"an AWS endpoint on another port", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com:8443"}, admin, false, "actor steps reach the S3 endpoint s3.eu-west-1.amazonaws.com only on port 443, not 8443"},
		{"an AWS endpoint over plain HTTP on 443", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com:443", Insecure: new(true)}, admin, false, "only on port 80, not 443"},
		{"a PrivateLink endpoint on another port", wfv1.S3Bucket{Endpoint: "bucket.vpce-1a2b3c4d-5e6f.s3.us-east-1.vpce.amazonaws.com:8443"}, admin, true, ""},
		{"a rewritten AWS endpoint", wfv1.S3Bucket{Endpoint: "s3.amazonaws.com"}, admin, false, "actor steps need a regional S3 endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule, err := S3StoreEgress(tc.bucket, tc.admin)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			if !tc.wantOwn {
				assert.Nil(t, rule)
				return
			}
			require.NotNil(t, rule)
			assert.Equal(t, S3EgressRule(tc.bucket), *rule)
		})
	}
}
