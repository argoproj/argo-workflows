package actors

import (
	"cmp"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/minio/minio-go/v7/pkg/s3utils"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// NoS3Endpoint is why an actor step refuses an S3 store without an
// endpoint, as a pod step does.
const NoS3Endpoint = "actor steps need an S3 endpoint; set endpoint, e.g. s3.<region>.amazonaws.com"

// S3EndpointRewritten says why an actor step refuses bucket's AWS endpoint,
// or is nil. minio-go signs the URLs of an AWS endpoint for the regional
// host of the bucket's region, s3.<region>.amazonaws.com, in place of the
// endpoint's host: for the global endpoint s3.amazonaws.com,
// s3-external-1.amazonaws.com, the s3-<region> and s3.dualstack hosts, S3
// Express zonal hosts, or an endpoint of another region than the bucket's.
// The actor's egress rule admits only the endpoint's host, so it could not
// reach those URLs. FIPS, PrivateLink and S3 Express regional endpoints
// keep their host. argo-agent checks the host of each URL it signs too,
// for what this cannot know, such as a region missing from minio-go's
// endpoint table, which includes the China regions.
func S3EndpointRewritten(bucket wfv1.S3Bucket) error {
	u := url.URL{Host: bucket.Endpoint}
	if !strings.HasSuffix(u.Hostname(), ".amazonaws.com") || !s3utils.IsAmazonEndpoint(u) ||
		s3utils.IsAmazonFIPSEndpoint(u) || s3utils.IsAmazonPrivateLinkEndpoint(u) || s3utils.IsAmazonExpressRegionalEndpoint(u) {
		return nil
	}
	// The region minio-go signs for: the bucket's, or else the endpoint's.
	region := cmp.Or(bucket.Region, s3utils.GetRegionFromURL(u), "<region>")
	if want := "s3." + region + ".amazonaws.com"; u.Hostname() != want {
		return fmt.Errorf("actor steps need a regional S3 endpoint, %s, not %s", want, u.Hostname())
	}
	return nil
}

// S3Endpoint is how an actor reaches an S3 store: the controller writes the
// store's egress rule from it, and argo-agent signs the store's URLs for
// it, so a signed URL's host is always the host the rule admits.
type S3Endpoint struct {
	// Endpoint is what an S3 client connects to, host[:port], without the
	// bucket.
	Endpoint string
	Region   string
	// Secure is false for a store with insecure: true, reached over plain
	// HTTP.
	Secure bool
	// VirtualHosted is set when URLs name the bucket in the host
	// (addressingStyle: virtual-hosted); otherwise they name it in the path.
	VirtualHosted bool
}

// S3EndpointOf is the endpoint of bucket's store.
func S3EndpointOf(bucket wfv1.S3Bucket) S3Endpoint {
	return S3Endpoint{
		Endpoint:      bucket.Endpoint,
		Region:        bucket.Region,
		Secure:        bucket.Insecure == nil || !*bucket.Insecure,
		VirtualHosted: bucket.AddressingStyle == "virtual-hosted",
	}
}

// Host is the host and port the URLs of an object in bucket name, which
// the store's egress rule admits.
func (e S3Endpoint) Host(bucket string) (string, int32) {
	host, port := e.Endpoint, int32(443)
	if !e.Secure {
		port = 80
	}
	if h, p, err := net.SplitHostPort(e.Endpoint); err == nil {
		host = h
		if n, err := strconv.ParseInt(p, 10, 32); err == nil {
			port = int32(n)
		}
	}
	if e.VirtualHosted {
		host = bucket + "." + host
	}
	return host, port
}

// S3EgressRule lets an actor reach the store of bucket at the host its
// signed URLs name: over TLS, passed through, or over plain HTTP for an
// insecure store.
func S3EgressRule(bucket wfv1.S3Bucket) EgressRule {
	e := S3EndpointOf(bucket)
	host, port := e.Host(bucket.Bucket)
	mode := EgressTLSPassthrough
	if !e.Secure {
		mode = EgressHTTP
	}
	return EgressRule{Host: host, Port: port, Mode: mode}
}
