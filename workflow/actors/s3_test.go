package actors

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		{"s3.cn-north-1.amazonaws.com.cn", "", ""},
		{"s3.cn-north-1.amazonaws.com.cn", "cn-northwest-1", "actor steps need a regional S3 endpoint, s3.cn-northwest-1.amazonaws.com.cn, not s3.cn-north-1.amazonaws.com.cn"},
		{"s3.dualstack.cn-north-1.amazonaws.com.cn", "", "actor steps need a regional S3 endpoint, s3.cn-north-1.amazonaws.com.cn, not s3.dualstack.cn-north-1.amazonaws.com.cn"},
		{"s3.cn-north-1.amazonaws.com", "", "actor steps need a regional S3 endpoint, s3.cn-north-1.amazonaws.com.cn, not s3.cn-north-1.amazonaws.com"},
		{"s3express-control.us-east-1.amazonaws.com", "us-east-2", "actor steps need a regional S3 endpoint, s3express-control.us-east-2.amazonaws.com, not s3express-control.us-east-1.amazonaws.com"},
		{"s3express-control-dualstack.us-east-1.amazonaws.com", "", "actor steps need a regional S3 endpoint, s3express-control.us-east-1.amazonaws.com, not s3express-control-dualstack.us-east-1.amazonaws.com"},
		{"ap.s3-outposts.us-east-1.amazonaws.com", "us-east-1", ""},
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

// minio-go signs a directory bucket's URLs for its zone's host, whatever the
// region.
func TestS3EndpointRewrittenDirectoryBucket(t *testing.T) {
	err := S3EndpointRewritten(wfv1.S3Bucket{Endpoint: "s3express-control.us-east-1.amazonaws.com", Region: "us-east-1", Bucket: "logs--use1-az4--x-s3"})
	require.EqualError(t, err, "actor steps can't use the S3 Express directory bucket logs--use1-az4--x-s3")
}

// fakeS3 answers the requests minio-go makes before it signs a URL: for the
// region of a bucket, and for a session with a directory bucket.
type fakeS3 struct{}

func (fakeS3) RoundTrip(req *http.Request) (*http.Response, error) {
	body := `<LocationConstraint>us-east-1</LocationConstraint>`
	if req.URL.Query().Has("session") {
		body = `<CreateSessionResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Credentials><AccessKeyId>key</AccessKeyId><SecretAccessKey>secret</SecretAccessKey><SessionToken>token</SessionToken><Expiration>2100-01-01T00:00:00Z</Expiration></Credentials></CreateSessionResult>`
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

// TestS3EndpointRewrittenMatchesMinio signs a URL for each endpoint, as
// argo-agent does, and checks S3EndpointRewritten and awsPortDropped accept
// exactly the endpoints minio-go keeps.
func TestS3EndpointRewrittenMatchesMinio(t *testing.T) {
	for _, bucket := range []string{"my-bucket", "logs--use1-az4--x-s3"} {
		for _, endpoint := range []string{
			"minio.argo.svc.cluster.local:9000",
			"s3.amazonaws.com", "s3-external-1.amazonaws.com", "s3-us-east-1.amazonaws.com",
			"s3.us-east-1.amazonaws.com", "s3.us-east-1.amazonaws.com:8443", "s3.dualstack.us-east-1.amazonaws.com",
			"s3-fips.us-east-1.amazonaws.com", "s3-fips.us-east-1.amazonaws.com:8443",
			"bucket.vpce-1a2b3c4d-5e6f.s3.us-east-1.vpce.amazonaws.com",
			"ap.s3-outposts.us-east-1.amazonaws.com",
			"s3.cn-north-1.amazonaws.com.cn", "s3.cn-north-1.amazonaws.com.cn:8443", "s3.dualstack.cn-north-1.amazonaws.com.cn", "s3.cn-north-1.amazonaws.com",
			"s3express-control.us-east-1.amazonaws.com", "s3express-control.us-east-1.amazonaws.com:8443",
			"s3express-control-dualstack.us-east-1.amazonaws.com", "s3express-use1-az4.us-east-1.amazonaws.com",
		} {
			for _, region := range []string{"", "us-east-1", "us-east-2", "cn-north-1"} {
				t.Run(endpoint+"/"+region+"/"+bucket, func(t *testing.T) {
					client, err := minio.New(endpoint, &minio.Options{
						Creds: credentials.NewStaticV4("key", "secret", ""), Secure: true, Region: region, BucketLookup: minio.BucketLookupPath,
						Transport: fakeS3{}, MaxRetries: 1,
					})
					require.NoError(t, err)
					client.SetS3EnableDualstack(false)
					u, err := client.PresignedGetObject(t.Context(), bucket, "object", time.Hour, nil)
					require.NoError(t, err)

					_, err = CheckS3Store(wfv1.S3Bucket{Endpoint: endpoint, Region: region, Bucket: bucket}, AdminHosts{})
					if u.Host == endpoint {
						require.NoError(t, err)
					} else {
						require.Error(t, err, "the URL is signed for %s", u.Host)
					}
				})
			}
		}
	}
}

func TestS3StoreOf(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bucket wfv1.S3Bucket
		want   S3Store
	}{
		{"secure", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com", Bucket: "b"}, S3Store{Host: "s3.eu-west-1.amazonaws.com", Port: 443, Secure: true}},
		{"virtual-hosted", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com", Bucket: "b", AddressingStyle: "virtual-hosted"}, S3Store{Host: "b.s3.eu-west-1.amazonaws.com", Port: 443, Secure: true}},
		{"insecure", wfv1.S3Bucket{Endpoint: "minio:9000", Bucket: "b", Insecure: new(true)}, S3Store{Host: "minio", Port: 9000}},
		{"insecure, default port", wfv1.S3Bucket{Endpoint: "minio", Bucket: "b", Insecure: new(true)}, S3Store{Host: "minio", Port: 80}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, S3StoreOf(tc.bucket))
		})
	}
}

// A store on a host the configuration lists needs no rule of its own, and is
// refused if its signed URLs can't work through the admin's rule.
func TestCheckS3Store(t *testing.T) {
	admin := AdminHosts{Key: "the admin's hosts", Admits: func(host string, port int32) bool {
		return port == 443 && (strings.EqualFold(host, "s3.example.com") || host == "b.s3.example.com")
	}}
	for _, tc := range []struct {
		name         string
		bucket       wfv1.S3Bucket
		admin        AdminHosts
		wantAdmitted bool
		wantErr      string
	}{
		{"no configuration", wfv1.S3Bucket{Endpoint: "s3.example.com"}, AdminHosts{}, false, ""},
		{"another host", wfv1.S3Bucket{Endpoint: "minio.example.com"}, admin, false, ""},
		{"another port", wfv1.S3Bucket{Endpoint: "s3.example.com:9000"}, admin, false, ""},
		{"another bucket's host", wfv1.S3Bucket{Endpoint: "s3.example.com", Bucket: "c", AddressingStyle: "virtual-hosted"}, admin, false, ""},
		{"the admin's host", wfv1.S3Bucket{Endpoint: "S3.example.com:443"}, admin, true, ""},
		{"the bucket's host", wfv1.S3Bucket{Endpoint: "s3.example.com", Bucket: "b", AddressingStyle: "virtual-hosted"}, admin, true, ""},
		{"insecure", wfv1.S3Bucket{Endpoint: "s3.example.com:443", Insecure: new(true)}, admin, false, "actors reach s3.example.com, a host in the admin's hosts, only over HTTPS"},
		{"an AWS endpoint", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com:443"}, admin, false, ""},
		{"an AWS endpoint over plain HTTP", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com:80", Insecure: new(true)}, admin, false, ""},
		{"an AWS endpoint on another port", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com:8443"}, admin, false, "actor steps reach the S3 endpoint s3.eu-west-1.amazonaws.com only on port 443, not 8443"},
		{"an AWS endpoint over plain HTTP on 443", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com:443", Insecure: new(true)}, admin, false, "only on port 80, not 443"},
		{"an AWS China endpoint on another port", wfv1.S3Bucket{Endpoint: "s3.cn-north-1.amazonaws.com.cn:8443"}, admin, false, "actor steps reach the S3 endpoint s3.cn-north-1.amazonaws.com.cn only on port 443, not 8443"},
		{"a PrivateLink endpoint on another port", wfv1.S3Bucket{Endpoint: "bucket.vpce-1a2b3c4d-5e6f.s3.us-east-1.vpce.amazonaws.com:8443"}, admin, false, ""},
		{"a rewritten AWS endpoint", wfv1.S3Bucket{Endpoint: "s3.amazonaws.com"}, admin, false, "actor steps need a regional S3 endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admitted, err := CheckS3Store(tc.bucket, tc.admin)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantAdmitted, admitted)
		})
	}
}
