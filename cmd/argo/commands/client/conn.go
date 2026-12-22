package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/argoproj/argo-workflows/v4"
	"github.com/argoproj/argo-workflows/v4/pkg/apiclient"
	"github.com/argoproj/argo-workflows/v4/pkg/apiclient/http1"
	"github.com/argoproj/argo-workflows/v4/util/kubeconfig"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

const savedTokenUnauthenticatedHint = "run 'argo auth login' again, or 'argo auth logout' to delete the saved token"

var (
	ArgoServerOpts = apiclient.ArgoServerOpts{}
	instanceID     string
	usedSavedToken bool
)

var (
	overrides    = clientcmd.ConfigOverrides{}
	envKubeFlags = map[string]string{}
)

var (
	explicitPath string
	Offline      bool
	OfflineFiles []string
)

// RecordEnvFlag records a persistent flag value that came from an ARGO_*
// environment variable rather than a CLI flag.
func RecordEnvFlag(name, val string) {
	if envKubeFlags == nil {
		envKubeFlags = map[string]string{}
	}
	envKubeFlags[name] = val
}

func AddKubectlFlagsToCmd(cmd *cobra.Command) {
	overrides = clientcmd.ConfigOverrides{}
	explicitPath = ""
	envKubeFlags = map[string]string{}
	kflags := clientcmd.RecommendedConfigOverrideFlags("")
	cmd.PersistentFlags().StringVar(&explicitPath, "kubeconfig", "", "Path to a kube config. Only required if out-of-cluster")
	clientcmd.BindOverrideFlags(&overrides, cmd.PersistentFlags(), kflags)
}

func GetConfig() clientcmd.ClientConfig {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	loadingRules.DefaultClientConfig = &clientcmd.DefaultClientConfig
	loadingRules.ExplicitPath = explicitPath
	return clientcmd.NewInteractiveDeferredLoadingClientConfig(loadingRules, &overrides, os.Stdin)
}

func AddAPIClientFlagsToCmd(cmd *cobra.Command) {
	cmd.PersistentFlags().StringVar(&instanceID, "instanceid", os.Getenv("ARGO_INSTANCEID"), "submit with a specific controller's instance id label. Default to the ARGO_INSTANCEID environment variable.")
	// "-s" like kubectl
	cmd.PersistentFlags().StringVarP(&ArgoServerOpts.URL, "argo-server", "s", os.Getenv("ARGO_SERVER"), "API server `host:port`. e.g. localhost:2746. Defaults to the ARGO_SERVER environment variable.")
	cmd.PersistentFlags().StringVar(&ArgoServerOpts.Path, "argo-base-href", os.Getenv("ARGO_BASE_HREF"), "Path to use with HTTP client due to Base HREF. Defaults to the ARGO_BASE_HREF environment variable.")
	cmd.PersistentFlags().BoolVar(&ArgoServerOpts.HTTP1, "argo-http1", os.Getenv("ARGO_HTTP1") == "true", "If true, use the HTTP client. Defaults to the ARGO_HTTP1 environment variable.")
	cmd.PersistentFlags().StringSliceVarP(&ArgoServerOpts.Headers, "header", "H", []string{}, "Sets additional header to all requests made by Argo CLI. (Can be repeated multiple times to add multiple headers, also supports comma separated headers) Used when ARGO_HTTP1 or --argo-http1 is set to true, and for HTTP requests such as 'argo auth login' preflight.")
	// "-e" for encrypted - like zip
	cmd.PersistentFlags().BoolVarP(&ArgoServerOpts.Secure, "secure", "e", os.Getenv("ARGO_SECURE") != "false", "Whether or not the server is using TLS with the Argo Server. Defaults to the ARGO_SECURE environment variable.")
	// "-k" like curl
	cmd.PersistentFlags().BoolVarP(&ArgoServerOpts.InsecureSkipVerify, "insecure-skip-verify", "k", os.Getenv("ARGO_INSECURE_SKIP_VERIFY") == "true", "If true, the Argo Server's certificate will not be checked for validity. This will make your HTTPS connections insecure. Defaults to the ARGO_INSECURE_SKIP_VERIFY environment variable.")
}

// NewHTTPClient builds an *http.Client and parses --header flags using the same
// TLS, proxy, and client-certificate settings as NewAPIClient.
func NewHTTPClient(checkRedirect func(*http.Request, []*http.Request) error) (*http.Client, http.Header, error) {
	opts, proxy, err := serverOptsAndProxy()
	if err != nil {
		return nil, nil, err
	}
	headers, err := http1.ParseHeaders(opts.Headers)
	if err != nil {
		return nil, nil, err
	}
	httpClient, err := http1.NewHTTPClient(apiclient.NewFacadeConfig(opts, "", proxy), checkRedirect)
	if err != nil {
		return nil, nil, err
	}
	return httpClient, headers, nil
}

// HTTPStatusError represents a non-200 HTTP response from the Argo Server.
type HTTPStatusError struct {
	StatusCode int
	Status     string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("request failed %s", e.Status)
}

// WithSavedTokenHint appends guidance to re-authenticate when the current command
// authenticated with a saved login token and the server rejected it.
func WithSavedTokenHint(err error) error {
	if err == nil || !usedSavedToken {
		return err
	}
	if s, ok := status.FromError(err); ok && s.Code() == codes.Unauthenticated {
		return fmt.Errorf("%w (%s)", err, savedTokenUnauthenticatedHint)
	}
	var httpErr *HTTPStatusError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w (%s)", err, savedTokenUnauthenticatedHint)
	}
	return err
}

func NewAPIClient(ctx context.Context) (context.Context, apiclient.Client, error) {
	usedSavedToken = false
	var authErr error
	ctxOut, apiClient, err := newAPIClient(ctx, func() string {
		authString, err := GetAuthString(ctx)
		if err != nil {
			authErr = err
			return ""
		}
		return authString
	})
	if authErr != nil {
		return nil, nil, authErr
	}
	return ctxOut, apiClient, err
}

// NewAPIClientWithAuth is like NewAPIClient, but authenticates with authString
// instead of looking it up, e.g. to check a token before saving it.
func NewAPIClientWithAuth(ctx context.Context, authString string) (context.Context, apiclient.Client, error) {
	usedSavedToken = false
	return newAPIClient(ctx, func() string { return authString })
}

func serverOptsAndProxy() (apiclient.ArgoServerOpts, func(*http.Request) (*url.URL, error), error) {
	// Reuse the explicit kubectl client certificate flags in server mode.
	ArgoServerOpts.ClientCert = overrides.AuthInfo.ClientCertificate
	ArgoServerOpts.ClientKey = overrides.AuthInfo.ClientKey
	ArgoServerOpts.CACert = overrides.ClusterInfo.CertificateAuthority
	if (ArgoServerOpts.ClientCert == "") != (ArgoServerOpts.ClientKey == "") {
		return apiclient.ArgoServerOpts{}, nil, errors.New("--client-certificate and --client-key must be provided together")
	}

	var proxy func(*http.Request) (*url.URL, error)
	if overrides.ClusterInfo.ProxyURL != "" {
		proxyURL, err := url.Parse(overrides.ClusterInfo.ProxyURL)
		if err != nil {
			return apiclient.ArgoServerOpts{}, nil, err
		}
		proxy = http.ProxyURL(proxyURL)
	}
	return ArgoServerOpts, proxy, nil
}

func newAPIClient(ctx context.Context, authSupplier func() string) (context.Context, apiclient.Client, error) {
	serverOpts, proxy, err := serverOptsAndProxy()
	if err != nil {
		return nil, nil, err
	}
	return apiclient.NewClientFromOptsWithContext(ctx,
		apiclient.Opts{
			ArgoServerOpts:       serverOpts,
			InstanceID:           instanceID,
			AuthSupplier:         authSupplier,
			ClientConfigSupplier: GetConfig,
			Offline:              Offline,
			OfflineFiles:         OfflineFiles,
			Proxy:                proxy,
		})
}

func Namespace(ctx context.Context) string {
	if Offline {
		return ""
	}
	if overrides.Context.Namespace != "" {
		return overrides.Context.Namespace
	}
	namespace, ok := os.LookupEnv("ARGO_NAMESPACE")
	if ok {
		return namespace
	}
	namespace, _, err := GetConfig().Namespace()
	if err != nil {
		logger := logging.RequireLoggerFromContext(ctx)
		logger.WithError(err).Error(ctx, "Failed to get namespace")
		os.Exit(1)
	}
	return namespace
}

func isExplicitKubeFlag(flagName, val string) bool {
	if val == "" {
		return false
	}
	envVal, fromEnv := envKubeFlags[flagName]
	return !fromEnv || val != envVal
}

// hasExplicitKubeAuth reports whether explicit kubectl credential or context
// flags were set that should take precedence over a saved token.
func hasExplicitKubeAuth() bool {
	return isExplicitKubeFlag("token", overrides.AuthInfo.Token) ||
		isExplicitKubeFlag("kubeconfig", explicitPath) ||
		isExplicitKubeFlag("context", overrides.CurrentContext) ||
		isExplicitKubeFlag("user", overrides.Context.AuthInfo) ||
		isExplicitKubeFlag("cluster", overrides.Context.Cluster) ||
		isExplicitKubeFlag("username", overrides.AuthInfo.Username) ||
		isExplicitKubeFlag("password", overrides.AuthInfo.Password)
}

func GetAuthString(ctx context.Context) (string, error) {
	usedSavedToken = false
	if envToken, ok := os.LookupEnv("ARGO_TOKEN"); ok {
		return envToken, nil
	}
	if ArgoServerOpts.URL != "" && !hasExplicitKubeAuth() {
		server := ServerKey()
		stored, err := LoadToken(server)
		if err != nil {
			logging.RequireLoggerFromContext(ctx).WithError(err).Warn(ctx, "Failed to read saved tokens; falling back to kubeconfig")
		} else if stored != nil {
			if stored.Expired(time.Now()) {
				return "", fmt.Errorf("the token saved by 'argo auth login' for %s has expired: %s", server, savedTokenUnauthenticatedHint)
			}
			usedSavedToken = true
			return stored.Token, nil
		}
	}
	restConfig, err := GetConfig().ClientConfig()
	if err != nil {
		return "", err
	}
	version := argo.GetVersion()
	restConfig = restclient.AddUserAgent(restConfig, fmt.Sprintf("argo-workflows/%s argo-cli", version.Version))
	authString, err := kubeconfig.GetAuthString(ctx, restConfig, explicitPath)
	if err != nil {
		return "", err
	}
	return authString, nil
}
