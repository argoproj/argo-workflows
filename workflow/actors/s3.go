package actors

import (
	"net"
	"strconv"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// awsDefaultRegion is the region of an S3 store that names none, as the S3
// artifact driver's default.
const awsDefaultRegion = "us-east-1"

// S3Endpoint is how an actor reaches an S3 store: the controller writes the
// store's egress rule from it, and argo-agent signs the store's URLs for
// it, so a signed URL's host is always the host the rule admits.
type S3Endpoint struct {
	// Endpoint is what an S3 client connects to, host[:port], without the
	// bucket: the store's endpoint, or the region's AWS endpoint when it has
	// none.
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
	e := S3Endpoint{
		Endpoint:      bucket.Endpoint,
		Region:        bucket.Region,
		Secure:        bucket.Insecure == nil || !*bucket.Insecure,
		VirtualHosted: bucket.AddressingStyle == "virtual-hosted",
	}
	if e.Endpoint == "" {
		if e.Region == "" {
			e.Region = awsDefaultRegion
		}
		e.Endpoint = "s3." + e.Region + ".amazonaws.com"
	}
	return e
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
