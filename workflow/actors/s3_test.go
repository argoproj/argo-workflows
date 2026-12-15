package actors

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

func TestS3EndpointRewritten(t *testing.T) {
	for _, tc := range []struct {
		endpoint, region string
		// want is the regional endpoint asked for, empty when the
		// endpoint is kept.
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
		{"s3.amazonaws.com", "", "s3.<region>.amazonaws.com"},
		{"s3.amazonaws.com", "eu-west-1", "s3.eu-west-1.amazonaws.com"},
		{"s3-external-1.amazonaws.com", "", "s3.<region>.amazonaws.com"},
		{"s3-eu-west-1.amazonaws.com", "", "s3.eu-west-1.amazonaws.com"},
		{"s3.dualstack.eu-west-1.amazonaws.com", "eu-west-1", "s3.eu-west-1.amazonaws.com"},
		{"s3express-control.us-east-1.amazonaws.com", "us-east-1", ""},
		{"s3.cn-north-1.amazonaws.com.cn", "cn-north-1", ""},
		{"s3express-use1-az4.us-east-1.amazonaws.com", "us-east-1", "s3.us-east-1.amazonaws.com"},
		{"s3.eu-west-1.amazonaws.com", "us-east-1", "s3.us-east-1.amazonaws.com"},
	} {
		t.Run(tc.endpoint+"/"+tc.region, func(t *testing.T) {
			err := S3EndpointRewritten(wfv1.S3Bucket{Endpoint: tc.endpoint, Region: tc.region, Bucket: "my-bucket"})
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, "actor steps need a regional S3 endpoint, "+tc.want+", not "+tc.endpoint, err.Error())
		})
	}
}
