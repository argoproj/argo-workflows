package actors

import (
	"cmp"
	"fmt"
	"iter"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/minio/minio-go/v7/pkg/s3utils"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// StoredArtifacts yields "inputs" or "outputs" with each artifact of tmpl that
// needs a store: all but raw inputs, whose data is in the template.
func StoredArtifacts(tmpl *wfv1.Template) iter.Seq2[string, *wfv1.Artifact] {
	return func(yield func(string, *wfv1.Artifact) bool) {
		for i := range tmpl.Inputs.Artifacts {
			if art := &tmpl.Inputs.Artifacts[i]; art.Raw == nil && !yield("inputs", art) {
				return
			}
		}
		for i := range tmpl.Outputs.Artifacts {
			if !yield("outputs", &tmpl.Outputs.Artifacts[i]) {
				return
			}
		}
	}
}

// S3Store is the host and port an actor reaches an S3 store at: the host the
// URLs argo-agent signs for the store name.
type S3Store struct {
	Host string
	Port int32
	// Secure is false for a store with insecure: true, reached over plain
	// HTTP.
	Secure bool
}

// S3StoreOf is the store of bucket, as the URLs of an object in it name it.
// The host holds the bucket's name only with addressingStyle virtual-hosted:
// argo-agent signs path-style URLs for any other style.
func S3StoreOf(bucket wfv1.S3Bucket) S3Store {
	secure := bucket.IsSecure()
	host, port := bucket.Endpoint, int32(443)
	if !secure {
		port = 80
	}
	if h, p, err := net.SplitHostPort(bucket.Endpoint); err == nil {
		host = h
		if n, err := strconv.ParseInt(p, 10, 32); err == nil {
			port = int32(n)
		}
	}
	if bucket.AddressingStyle == "virtual-hosted" {
		host = bucket.Bucket + "." + host
	}
	return S3Store{Host: host, Port: port, Secure: secure}
}

// s3ExpressBucketSuffix ends the name of every S3 Express directory bucket,
// and of no other bucket.
const s3ExpressBucketSuffix = "--x-s3"

// S3EndpointRewritten says why an actor step refuses bucket's AWS endpoint,
// or is nil. minio-go signs the URLs of an AWS endpoint for a host it
// derives from the bucket's region, in place of the endpoint's host:
// s3.<region>.amazonaws.com, with .cn after it in the China regions. That is
// another host for the global endpoint s3.amazonaws.com,
// s3-external-1.amazonaws.com, the s3-<region> hosts, S3 Express zonal hosts,
// an endpoint of another region than the bucket's, and the s3.dualstack hosts,
// as argo-agent turns minio-go's dual-stack default off when it signs. For an
// S3 Express regional endpoint the host is the region's regional endpoint, or
// the zone's for a directory bucket. An actor may reach only the endpoint's
// host, so it could not reach those URLs. FIPS and PrivateLink endpoints keep
// their host.
func S3EndpointRewritten(bucket wfv1.S3Bucket) error {
	u := url.URL{Host: bucket.Endpoint}
	if !replacedByMinio(u) {
		return nil
	}
	express := s3utils.IsAmazonExpressRegionalEndpoint(u)
	if express && strings.HasSuffix(bucket.Bucket, s3ExpressBucketSuffix) {
		return fmt.Errorf("actor steps can't use the S3 Express directory bucket %s", bucket.Bucket)
	}
	// The region minio-go signs for: the bucket's, or else the endpoint's.
	region := cmp.Or(bucket.Region, s3utils.GetRegionFromURL(u), "<region>")
	service, domain := "s3", ".amazonaws.com"
	switch {
	case express:
		service = "s3express-control"
	case strings.HasPrefix(region, "cn-"):
		domain = ".amazonaws.com.cn"
	}
	if want := service + "." + region + domain; u.Hostname() != want {
		return fmt.Errorf("actor steps need a regional S3 endpoint, %s, not %s", want, u.Hostname())
	}
	return nil
}

// AdminHosts are the hosts the actor runtime's configuration lets every actor
// reach, so that an S3 store on one needs no rule of its own.
type AdminHosts struct {
	// Key names the configuration that lists the hosts, for messages.
	Key string
	// Admits reports whether the configuration lists host, reached over
	// HTTPS on port. Nil lists none.
	Admits func(host string, port int32) bool
}

// admits reports whether a lists host and port.
func (a AdminHosts) admits(host string, port int32) bool {
	return a.Admits != nil && a.Admits(host, port)
}

// CheckS3Store returns an error if an actor can't reach the store of bucket
// with a signed URL: its endpoint is rewritten (S3EndpointRewritten), its
// port dropped (awsPortDropped), or admin lists its host but the URL can't
// work through it. It reports whether admin lists the store, so the store
// needs no rule of its own.
func CheckS3Store(bucket wfv1.S3Bucket, admin AdminHosts) (bool, error) {
	if err := S3EndpointRewritten(bucket); err != nil {
		return false, err
	}
	store := S3StoreOf(bucket)
	if err := awsPortDropped(bucket, store); err != nil {
		return false, err
	}
	if !admin.admits(store.Host, store.Port) {
		return false, nil
	}
	if !store.Secure {
		return false, fmt.Errorf("actors reach %s, a host in %s, only over HTTPS, but the S3 location sets insecure: true", store.Host, admin.Key)
	}
	return true, nil
}

// replacedByMinio reports whether minio-go signs URLs for a host it derives
// itself, without a port, in place of the endpoint u.
func replacedByMinio(u url.URL) bool {
	return s3utils.IsAmazonEndpoint(u) && !s3utils.IsAmazonFIPSEndpoint(u) && !s3utils.IsAmazonPrivateLinkEndpoint(u)
}

// awsPortDropped says why an actor step refuses the port of bucket's AWS
// endpoint, whose store is store, or is nil: minio-go signs the URLs of an
// AWS endpoint without its port, so they are for the scheme's default.
func awsPortDropped(bucket wfv1.S3Bucket, store S3Store) error {
	u := url.URL{Host: bucket.Endpoint}
	if !replacedByMinio(u) {
		return nil
	}
	bucket.Endpoint = u.Hostname()
	if defaultPort := S3StoreOf(bucket).Port; store.Port != defaultPort {
		return fmt.Errorf("actor steps reach the S3 endpoint %s only on port %d, not %d", store.Host, defaultPort, store.Port)
	}
	return nil
}
