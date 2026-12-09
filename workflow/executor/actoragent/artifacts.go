package actoragent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"k8s.io/client-go/kubernetes"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util"
	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

// This file gives an actor's task its S3 artifacts by pre-signed URL. No
// credential enters the actor: before argo-agent hands a task out, it
// replaces each of its S3 artifacts with an HTTP artifact whose URL it
// signed with the store's access keys, for one operation on one object
// (GET for an input, PUT for an output). When the result comes back it
// puts the real locations back, so the workflow never records a signed
// URL.

const (
	// DefaultSignedURLLifetime is how long a signed URL stays valid at
	// most (actors.signedURLLifetime).
	DefaultSignedURLLifetime = 6 * time.Hour
	// maxSignedURLLifetime is the longest S3 signs a URL for.
	maxSignedURLLifetime = 7 * 24 * time.Hour
	// minSignedURLLifetime is the shortest lifetime a URL is signed for,
	// for a task already past its deadline, which its executor fails.
	minSignedURLLifetime = time.Second
	// archiveLogsWarning is added to the node message of an actor step
	// whose artifact repository archives logs: actors don't archive them.
	archiveLogsWarning = "logs are not archived for actor steps (archiveLogs is set by the artifact repository)"
	// errNoSecretKeys refuses an S3 store whose credentials aren't access
	// keys from Secrets: argo-agent couldn't sign with them.
	errNoSecretKeys = "actor steps need S3 access keys from a Secret; IRSA, workload identity and useSDKCreds are not implemented yet"
)

// signedURLPattern matches a URL that carries an S3 signature, up to its
// query, so a message never records one.
var signedURLPattern = regexp.MustCompile(`(https?://[^\s?"']+)\?[^\s"']*X-Amz-Signature=[^\s"']*`)

// artifactSigner signs the URLs of a task's S3 artifacts.
type artifactSigner struct {
	kube      kubernetes.Interface
	namespace string
	// lifetime is how long a URL stays valid at most.
	lifetime time.Duration
	now      func() time.Time
}

// urlLifetime is how long the URLs of a task with the deadline and grace
// period stay valid: the signer's lifetime, or until the task's deadline
// plus its grace period, whichever is sooner.
func (a *artifactSigner) urlLifetime(deadline time.Time, grace time.Duration) time.Duration {
	lifetime := min(a.lifetime, maxSignedURLLifetime)
	if !deadline.IsZero() {
		lifetime = min(lifetime, deadline.Add(grace).Sub(a.now()))
	}
	return max(lifetime, minSignedURLLifetime)
}

// prepare replaces every S3 artifact of tmpl, which the controller wrote
// for a pod's executor, with an HTTP artifact whose URL it signed for
// lifetime, and removes its archive location, which an actor doesn't use.
// It fails, naming the artifact, for any other kind of artifact and any S3
// store whose credentials aren't access keys from Secrets.
func (a *artifactSigner) prepare(ctx context.Context, tmpl *wfv1.Template, lifetime time.Duration) error {
	keys := secretCache{}
	for i := range tmpl.Inputs.Artifacts {
		art := &tmpl.Inputs.Artifacts[i]
		loc, err := inputLocation(tmpl, art)
		if err != nil {
			return err
		}
		if loc == nil {
			continue
		}
		u, err := a.sign(ctx, keys, art.Name, loc, lifetime, false)
		if err != nil {
			return err
		}
		art.ArtifactLocation = wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: u}}
	}
	for i := range tmpl.Outputs.Artifacts {
		art := &tmpl.Outputs.Artifacts[i]
		if art.GetArchive().None != nil {
			return fmt.Errorf("output artifact %q: archive: none is not implemented yet for actor steps: a signed URL carries a single object", art.Name)
		}
		loc, err := outputLocation(tmpl, art)
		if err != nil {
			return err
		}
		driverLoc := loc.DeepCopy()
		if err = driverLoc.Relocate(tmpl.ArchiveLocation); err != nil {
			return fmt.Errorf("output artifact %q: %w", art.Name, err)
		}
		u, err := a.sign(ctx, keys, art.Name, driverLoc, lifetime, true)
		if err != nil {
			return err
		}
		art.ArtifactLocation = wfv1.ArtifactLocation{HTTP: &wfv1.HTTPArtifact{URL: u}}
	}
	tmpl.ArchiveLocation = nil
	return nil
}

// inputLocation is where the input artifact is, with the archive
// location's bucket if it names only a key, as a pod's executor finds it,
// or nil for an optional artifact that wasn't supplied.
func inputLocation(tmpl *wfv1.Template, art *wfv1.Artifact) (*wfv1.ArtifactLocation, error) {
	if !art.HasLocationOrKey() {
		if art.Optional {
			return nil, nil
		}
		return nil, fmt.Errorf("required input artifact %q not supplied", art.Name)
	}
	loc := art.ArtifactLocation.DeepCopy()
	if err := loc.Relocate(tmpl.ArchiveLocation); err != nil {
		return nil, fmt.Errorf("input artifact %q: %w", art.Name, err)
	}
	return loc, nil
}

// outputLocation is where the output artifact is saved, as a pod's
// executor records it: its own location, or, without a key, the archive
// location's kind with the archive key and the file name the executor
// gives the artifact (WorkflowExecutor.stageArchiveFile).
func outputLocation(tmpl *wfv1.Template, art *wfv1.Artifact) (*wfv1.ArtifactLocation, error) {
	loc := art.ArtifactLocation.DeepCopy()
	if loc.HasKey() {
		return loc, nil
	}
	key, err := tmpl.ArchiveLocation.GetKey()
	if err != nil {
		return nil, fmt.Errorf("output artifact %q: %w", art.Name, err)
	}
	kind, err := tmpl.ArchiveLocation.Get()
	if err != nil {
		return nil, fmt.Errorf("output artifact %q: %w", art.Name, err)
	}
	if err := loc.SetType(kind); err != nil {
		return nil, fmt.Errorf("output artifact %q: %w", art.Name, err)
	}
	if err := loc.SetKey(path.Join(key, outputFileName(art))); err != nil {
		return nil, fmt.Errorf("output artifact %q: %w", art.Name, err)
	}
	return loc, nil
}

// outputFileName is the name the executor saves an output artifact under
// in its archive location: <name>.tgz for a tarball, the default,
// <name>.zip for a zip, and the base name of its path when not archived.
func outputFileName(art *wfv1.Artifact) string {
	archive := art.GetArchive()
	switch {
	case archive.None != nil:
		return filepath.Base(art.Path)
	case archive.Zip != nil:
		return art.Name + ".zip"
	}
	return art.Name + ".tgz"
}

// secretCache holds the Secret values read for one task.
type secretCache map[string]string

// sign returns the URL of loc, which must be an S3 location reached with
// access keys from Secrets, signed for lifetime: for a PUT if put, else a
// GET.
func (a *artifactSigner) sign(ctx context.Context, keys secretCache, name string, loc *wfv1.ArtifactLocation, lifetime time.Duration, put bool) (string, error) {
	s3, err := s3Location(loc)
	if err != nil {
		return "", fmt.Errorf("artifact %q: %w", name, err)
	}
	accessKey, err := a.secret(ctx, keys, s3.AccessKeySecret.Name, s3.AccessKeySecret.Key)
	if err != nil {
		return "", fmt.Errorf("artifact %q: failed to read the S3 access key: %w", name, err)
	}
	secretKey, err := a.secret(ctx, keys, s3.SecretKeySecret.Name, s3.SecretKeySecret.Key)
	if err != nil {
		return "", fmt.Errorf("artifact %q: failed to read the S3 secret key: %w", name, err)
	}
	var sessionToken string
	if ref := s3.SessionTokenSecret; ref != nil {
		if sessionToken, err = a.secret(ctx, keys, ref.Name, ref.Key); err != nil {
			return "", fmt.Errorf("artifact %q: failed to read the S3 session token: %w", name, err)
		}
	}
	// The URL's host is the one the actor's egress rule admits: both come
	// from actors.S3EndpointOf.
	endpoint := actors.S3EndpointOf(s3.S3Bucket)
	lookup := minio.BucketLookupPath
	if endpoint.VirtualHosted {
		lookup = minio.BucketLookupDNS
	}
	client, err := minio.New(endpoint.Endpoint, &minio.Options{
		Creds:        credentials.NewStaticV4(strings.TrimSpace(accessKey), strings.TrimSpace(secretKey), strings.TrimSpace(sessionToken)),
		Secure:       endpoint.Secure,
		Region:       endpoint.Region,
		BucketLookup: lookup,
	})
	if err != nil {
		return "", fmt.Errorf("artifact %q: %w", name, err)
	}
	// Dual-stack would sign for s3.dualstack.<region>.amazonaws.com, a host
	// the actor's egress rule doesn't admit.
	client.SetS3EnableDualstack(false)
	var u *url.URL
	if put {
		u, err = client.PresignedPutObject(ctx, s3.Bucket, s3.Key, lifetime)
	} else {
		u, err = client.PresignedGetObject(ctx, s3.Bucket, s3.Key, lifetime, nil)
	}
	if err != nil {
		return "", fmt.Errorf("artifact %q: failed to sign its URL: %w", name, err)
	}
	return u.String(), nil
}

// s3Location is loc's S3 location, if it is one whose URLs argo-agent can
// sign: in a bucket, reached with access keys from Secrets.
func s3Location(loc *wfv1.ArtifactLocation) (*wfv1.S3Artifact, error) {
	if loc.S3 == nil {
		kind := "these"
		if v, err := loc.Get(); err == nil {
			kind = strings.TrimSuffix(strings.TrimPrefix(fmt.Sprintf("%T", v), "*v1alpha1."), "Artifact")
		}
		return nil, fmt.Errorf("actor steps load and save only S3 artifacts; %s artifacts are not implemented yet", kind)
	}
	s3 := loc.S3
	switch {
	case s3.UseSDKCreds, s3.RoleARN != "", s3.AccessKeySecret == nil, s3.SecretKeySecret == nil:
		return nil, errors.New(errNoSecretKeys)
	case s3.CreateBucketIfNotPresent != nil:
		return nil, errors.New("createBucketIfNotPresent is not implemented yet for actor steps: a signed URL cannot create a bucket")
	case s3.CASecret != nil:
		return nil, errors.New("caSecret is not implemented yet for actor steps: the actor verifies the S3 endpoint against its own roots")
	case s3.EncryptionOptions != nil && (s3.EncryptionOptions.EnableEncryption || s3.EncryptionOptions.KmsKeyId != "" || s3.EncryptionOptions.ServerSideCustomerKeySecret != nil):
		return nil, errors.New("S3 encryptionOptions are not implemented yet for actor steps")
	case s3.Bucket == "":
		return nil, errors.New("the S3 location has no bucket")
	}
	return s3, nil
}

func (a *artifactSigner) secret(ctx context.Context, keys secretCache, name, key string) (string, error) {
	id := name + "/" + key
	if v, ok := keys[id]; ok {
		return v, nil
	}
	data, err := util.GetSecrets(ctx, a.kube, a.namespace, name, key)
	if err != nil {
		return "", err
	}
	keys[id] = string(data)
	return keys[id], nil
}

// restore keeps only the outputs tmpl, the task's template as the
// controller wrote it, declares, taking every field but the produced value
// from tmpl, so a sandbox cannot point an artifact at another bucket or key,
// or set an undeclared or global parameter. It puts the real locations of
// the output artifacts back, and removes every signed URL from the result.
// It adds a warning to the message if the artifact repository archives
// logs, which actor steps don't. It returns what it dropped.
func restore(tmpl *wfv1.Template, result *wfv1.NodeResult) (dropped []string, err error) {
	if outputs := result.Outputs; outputs != nil {
		var params []wfv1.Parameter
		for _, p := range outputs.Parameters {
			i := slices.IndexFunc(tmpl.Outputs.Parameters, func(d wfv1.Parameter) bool { return d.Name == p.Name })
			if i < 0 {
				dropped = append(dropped, fmt.Sprintf("parameter %q", p.Name))
				continue
			}
			kept := *tmpl.Outputs.Parameters[i].DeepCopy()
			kept.Value = p.Value
			params = append(params, kept)
		}
		outputs.Parameters = params
		var arts wfv1.Artifacts
		for _, art := range outputs.Artifacts {
			i := slices.IndexFunc(tmpl.Outputs.Artifacts, func(d wfv1.Artifact) bool { return d.Name == art.Name })
			if i < 0 {
				dropped = append(dropped, fmt.Sprintf("artifact %q", art.Name))
				continue
			}
			out := &tmpl.Outputs.Artifacts[i]
			loc, err := outputLocation(tmpl, out)
			if err != nil {
				return dropped, err
			}
			kept := *out.DeepCopy()
			kept.ArtifactLocation = *loc
			arts = append(arts, kept)
		}
		outputs.Artifacts = arts
	}
	result.Message = signedURLPattern.ReplaceAllString(result.Message, "$1")
	if tmpl.ArchiveLocation.IsArchiveLogs() {
		if result.Message == "" {
			result.Message = archiveLogsWarning
		} else {
			result.Message += "; " + archiveLogsWarning
		}
	}
	return dropped, nil
}
