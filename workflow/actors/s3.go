package actors

import (
	"net"
	"strconv"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

// EndpointOf is the endpoint a URL's host, with its port if it has one, is
// reached at.
func EndpointOf(host string, tls bool) Endpoint {
	e := Endpoint{Host: host, Port: 443, TLS: tls}
	if !tls {
		e.Port = 80
	}
	if h, p, err := net.SplitHostPort(host); err == nil {
		e.Host = h
		if n, err := strconv.ParseInt(p, 10, 32); err == nil {
			e.Port = int32(n)
		}
	}
	return e
}

// S3StoreOf is the store of bucket, as the URLs of an object in it name it.
// The host holds the bucket's name only with addressingStyle virtual-hosted:
// argo-agent signs path-style URLs for any other style.
func S3StoreOf(bucket wfv1.S3Bucket) Endpoint {
	store := EndpointOf(bucket.Endpoint, bucket.IsSecure())
	if bucket.AddressingStyle == "virtual-hosted" {
		store.Host = bucket.Bucket + "." + store.Host
	}
	return store
}
