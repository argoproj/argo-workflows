package actors

import (
	"testing"

	"github.com/stretchr/testify/assert"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

func TestS3StoreOf(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bucket wfv1.S3Bucket
		want   Endpoint
	}{
		{"secure", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com", Bucket: "b"}, Endpoint{Host: "s3.eu-west-1.amazonaws.com", Port: 443, TLS: true}},
		{"virtual-hosted", wfv1.S3Bucket{Endpoint: "s3.eu-west-1.amazonaws.com", Bucket: "b", AddressingStyle: "virtual-hosted"}, Endpoint{Host: "b.s3.eu-west-1.amazonaws.com", Port: 443, TLS: true}},
		{"insecure", wfv1.S3Bucket{Endpoint: "minio:9000", Bucket: "b", Insecure: new(true)}, Endpoint{Host: "minio", Port: 9000}},
		{"insecure, default port", wfv1.S3Bucket{Endpoint: "minio", Bucket: "b", Insecure: new(true)}, Endpoint{Host: "minio", Port: 80}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, S3StoreOf(tc.bucket))
		})
	}
}
