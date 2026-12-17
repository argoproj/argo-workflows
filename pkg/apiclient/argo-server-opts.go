package apiclient

import (
	"fmt"
	"net/http"
)

type ArgoServerOpts struct {
	// argo server host port, must be `host:port`, e.g. localhost:2746
	URL string
	// any base path needed (e.g. due to being behind an ingress)
	Path               string
	Secure             bool
	InsecureSkipVerify bool
	// whether or not to use HTTP1
	HTTP1 bool
	// use custom http client
	HTTP1Client *http.Client
	Headers     []string
	// client certificate and key file paths
	ClientCert string
	ClientKey  string
	// certificate authority file path
	CACert string
	// UnauthenticatedHint, if non-empty, is appended to Unauthenticated RPC errors
	// from the Argo Server (e.g. when authenticating with a saved login token).
	UnauthenticatedHint string
}

func (o ArgoServerOpts) GetURL() string {
	if o.Secure {
		return "https://" + o.URL + o.Path
	}
	return "http://" + o.URL + o.Path
}

func (o ArgoServerOpts) String() string {
	return fmt.Sprintf("(url=%s,path=%s,secure=%v,insecureSkipVerify=%v,http=%v,clientCert=%v,clientKey=%v,caCert=%v)", o.URL, o.Path, o.Secure, o.InsecureSkipVerify, o.HTTP1, o.ClientCert, o.ClientKey, o.CACert)
}
