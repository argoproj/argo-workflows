package actors

import (
	"cmp"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/minio/minio-go/v7/pkg/s3utils"

	"github.com/argoproj/argo-workflows/v4/config"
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
	if !replacedByMinio(u) {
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

// S3StoreEgress is the egress rule an actor needs to reach the store of
// bucket (S3EgressRule), or nil if a rule of admin's, the
// actors.substrate.egress configuration, already admits it: Agent Substrate
// lets only one rule decide a host and port. The actor's executor trusts the
// gateway that intercepts an admin rule's connections, so a signed URL works
// through it. It is an error if a signed URL can't reach the store: its
// endpoint is rewritten (S3EndpointRewritten, awsPortDropped), or the admin's
// rule decides its host but the URL can't work through it.
func S3StoreEgress(bucket wfv1.S3Bucket, admin *config.SubstrateConfig) (*EgressRule, error) {
	if err := S3EndpointRewritten(bucket); err != nil {
		return nil, err
	}
	rule := S3EgressRule(bucket)
	if err := awsPortDropped(bucket, rule); err != nil {
		return nil, err
	}
	decides := admin.EgressRuleFor(rule.Host, rule.Port)
	switch {
	case decides == nil:
		return &rule, nil
	case rule.Mode == EgressHTTP:
		return nil, fmt.Errorf("actors reach %s, a host in actors.substrate.egress, only over HTTPS, but the S3 location sets insecure: true", rule.Host)
	case decides.Credential != nil && strings.EqualFold(decides.Credential.GetHeader(), "Authorization"):
		return nil, fmt.Errorf("the actors.substrate.egress rule for %s puts a credential in the Authorization header, which the store would take for its own", rule.Host)
	}
	return nil, nil
}

// replacedByMinio reports whether minio-go signs URLs for a host of its own
// in place of the endpoint u.
func replacedByMinio(u url.URL) bool {
	return strings.HasSuffix(u.Hostname(), ".amazonaws.com") && s3utils.IsAmazonEndpoint(u) &&
		!s3utils.IsAmazonFIPSEndpoint(u) && !s3utils.IsAmazonPrivateLinkEndpoint(u) && !s3utils.IsAmazonExpressRegionalEndpoint(u)
}

// awsPortDropped says why an actor step refuses the port of bucket's AWS
// endpoint, whose egress rule is rule, or is nil: minio-go signs the URLs of
// an AWS endpoint without its port, so they are for the scheme's default.
func awsPortDropped(bucket wfv1.S3Bucket, rule EgressRule) error {
	if !replacedByMinio(url.URL{Host: bucket.Endpoint}) {
		return nil
	}
	defaultPort := int32(443)
	if rule.Mode == EgressHTTP {
		defaultPort = 80
	}
	if rule.Port != defaultPort {
		return fmt.Errorf("actor steps reach the S3 endpoint %s only on port %d, not %d", rule.Host, defaultPort, rule.Port)
	}
	return nil
}

// HostPort is the host and port the rule admits.
func (r EgressRule) HostPort() string {
	return net.JoinHostPort(r.Host, strconv.Itoa(int(r.Port)))
}

// SameHost reports whether the rules admit the same host, compared
// case-insensitively, and port.
func (r EgressRule) SameHost(o EgressRule) bool {
	return strings.EqualFold(r.Host, o.Host) && r.Port == o.Port
}
