package entrypoint

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"

	"github.com/google/go-containerregistry/pkg/authn/k8schain"
	"github.com/google/go-containerregistry/pkg/name"
	pkgv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"

	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

type containerRegistryIndex struct {
	kubernetesClient kubernetes.Interface
}

func (i *containerRegistryIndex) Lookup(ctx context.Context, image string, options Options) (*Image, error) {
	kc, err := k8schain.New(ctx, i.kubernetesClient, k8schain.Options{
		Namespace:          options.Namespace,
		ServiceAccountName: options.ServiceAccountName,
		ImagePullSecrets:   imagePullSecretNames(options.ImagePullSecrets),
	})
	if err != nil {
		return nil, err
	}
	ref, err := name.ParseReference(image)
	if err != nil {
		return nil, err
	}
	var defaultPlatform = pkgv1.Platform{
		Architecture: runtime.GOARCH,
		OS:           runtime.GOOS,
	}
	img, err := remote.Image(ref, remote.WithAuthFromKeychain(kc), remote.WithPlatform(defaultPlatform))
	if err != nil {
		return nil, registryError(ctx, ref.Context().RegistryStr(), err)
	}
	f, err := img.ConfigFile()
	if err != nil {
		return nil, registryError(ctx, ref.Context().RegistryStr(), err)
	}
	return &Image{
		Entrypoint: f.Config.Entrypoint,
		Cmd:        f.Config.Cmd,
	}, nil
}

// registryError says how a request to the registry failed, without what was sent back.
// The registry chooses where its token service and redirects lead, and this error ends up in the workflow's status,
// so it only gives the status of a response from the registry's own host.
func registryError(ctx context.Context, registry string, err error) error {
	// Only operators read the controller log, so the full error, with whatever was sent back, goes there for them to debug with.
	logging.RequireLoggerFromContext(ctx).WithField("registry", registry).WithError(err).Warn(ctx, "failed to look up the image's entrypoint in its registry")
	msg := "could not read the image's command from the registry"
	if transportErr, ok := errors.AsType[*transport.Error](err); ok && transportErr.Request != nil && transportErr.Request.URL.Host == registry {
		msg = fmt.Sprintf("the registry responded with status %d %s", transportErr.StatusCode, http.StatusText(transportErr.StatusCode))
	}
	if errorsutil.IsTransientErrQuiet(ctx, err) {
		return errorsutil.NewErrTransient(msg)
	}
	return errors.New(msg)
}

func imagePullSecretNames(secrets []v1.LocalObjectReference) []string {
	var v []string
	for _, s := range secrets {
		v = append(v, s.Name)
	}
	return v
}
