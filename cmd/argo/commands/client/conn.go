package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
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

var overrides = clientcmd.ConfigOverrides{}

var (
	explicitPath string
	Offline      bool
	OfflineFiles []string
)

func AddKubectlFlagsToCmd(cmd *cobra.Command) {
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
	cmd.PersistentFlags().StringSliceVarP(&ArgoServerOpts.Headers, "header", "H", []string{}, "Sets additional header to all requests made by Argo CLI. (Can be repeated multiple times to add multiple headers, also supports comma separated headers) Used only when either ARGO_HTTP1 or --argo-http1 is set to true.")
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
	httpClient, err := http1.NewHTTPClient(http1.FacadeConfig{
		InsecureSkipVerify: opts.InsecureSkipVerify,
		HTTPClient:         opts.HTTP1Client,
		Proxy:              proxy,
		ClientCert:         opts.ClientCert,
		ClientKey:          opts.ClientKey,
		CACert:             opts.CACert,
	}, true, checkRedirect)
	if err != nil {
		return nil, nil, err
	}
	return httpClient, headers, nil
}

// WithSavedTokenHint appends guidance to re-authenticate when the current command
// authenticated with a saved login token and the server rejected it.
func WithSavedTokenHint(err error) error {
	if err == nil || !usedSavedToken {
		return err
	}
	if s, ok := status.FromError(err); ok && s.Code() == codes.Unauthenticated {
		return status.Errorf(codes.Unauthenticated, "%s (%s)", s.Message(), savedTokenUnauthenticatedHint)
	}
	if strings.Contains(err.Error(), "401 Unauthorized") {
		return fmt.Errorf("%w (%s)", err, savedTokenUnauthenticatedHint)
	}
	return err
}

func NewAPIClient(ctx context.Context) (context.Context, apiclient.Client, error) {
	var resolvedAuth string
	usedSavedToken = false
	if !Offline && (ArgoServerOpts.HTTP1 || ArgoServerOpts.URL != "") &&
		(overrides.AuthInfo.ClientCertificate == "") == (overrides.AuthInfo.ClientKey == "") {
		var err error
		resolvedAuth, err = GetAuthString(ctx)
		if err != nil {
			logger := logging.RequireLoggerFromContext(ctx)
			logger.WithError(err).Error(ctx, "Failed to get auth string")
			os.Exit(1)
		}
	}
	return newAPIClient(ctx, func() string { return resolvedAuth })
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

// hasExplicitKubeAuth reports whether explicit kubectl credential or context
// flags were set that should take precedence over a saved token.
func hasExplicitKubeAuth() bool {
	return overrides.AuthInfo.Token != "" ||
		explicitPath != "" ||
		overrides.CurrentContext != "" ||
		overrides.Context.AuthInfo != "" ||
		overrides.Context.Cluster != "" ||
		overrides.AuthInfo.Username != "" ||
		overrides.AuthInfo.Password != ""
}

func GetAuthString(ctx context.Context) (string, error) {
	usedSavedToken = false
	envToken, hasEnvToken := os.LookupEnv("ARGO_TOKEN")
	// An explicit --token flag beats ARGO_TOKEN; root.go mirrors ARGO_TOKEN into
	// overrides.AuthInfo.Token when --token was not passed on the command line.
	hasExplicitTokenFlag := overrides.AuthInfo.Token != "" && (!hasEnvToken || overrides.AuthInfo.Token != envToken)
	if !hasExplicitTokenFlag {
		if hasEnvToken {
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
