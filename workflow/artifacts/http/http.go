package http

import (
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	errutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/retry"
	waitutil "github.com/argoproj/argo-workflows/v4/util/wait"
	"github.com/argoproj/argo-workflows/v4/workflow/artifacts/common"
)

// ArtifactDriver is the artifact driver for artifactory and http URLs
type ArtifactDriver struct {
	Username    string
	Password    string
	BearerToken string
	Client      *http.Client
}

var _ common.ArtifactDriver = &ArtifactDriver{}

// setAuth sets the Authorization header on an HTTP artifact request. A bearer
// token takes precedence over basic auth, and either one replaces an
// Authorization header from the artifact's headers.
func (h *ArtifactDriver) setAuth(req *http.Request) {
	switch {
	case h.BearerToken != "":
		req.Header.Set("Authorization", "Bearer "+h.BearerToken)
	case h.Username != "" && h.Password != "":
		req.SetBasicAuth(h.Username, h.Password)
	}
}

// retrieveContent requests the artifact. On failure the response holds only
// the status code, 0 if there was no response.
func (h *ArtifactDriver) retrieveContent(ctx context.Context, inputArtifact *wfv1.Artifact) (http.Response, error) {
	var req *http.Request
	var url string
	var err error
	switch {
	case inputArtifact.Artifactory != nil && inputArtifact.HTTP == nil:
		url = inputArtifact.Artifactory.URL
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return http.Response{}, redactErr(err)
		}
		req.SetBasicAuth(h.Username, h.Password)
	case inputArtifact.Artifactory == nil && inputArtifact.HTTP != nil:
		url = inputArtifact.HTTP.URL
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return http.Response{}, redactErr(err)
		}
		for _, h := range inputArtifact.HTTP.Headers {
			req.Header.Add(h.Name, h.Value)
		}
		h.setAuth(req)
	default:
		return http.Response{}, errors.InternalErrorf("Either Artifactory or HTTP artifact needs to be configured")
	}

	// On success the caller owns the response body: it is closed in either
	// `Load()` or `ArtifactServer.returnArtifact()`, which is the caller of
	// `OpenStream()`. On failure we close it here.
	res, err := h.Client.Do(req)
	if err != nil {
		return http.Response{}, redactErr(err)
	}
	if res.StatusCode == http.StatusNotFound {
		_ = res.Body.Close()
		return http.Response{StatusCode: res.StatusCode}, errors.New(errors.CodeNotFound, res.Status)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		_ = res.Body.Close()
		return http.Response{StatusCode: res.StatusCode}, errors.InternalErrorf("loading content from %s failed with reason: %s", redact(url), res.Status)
	}
	return *res, nil
}

// Load reads the artifact from the URL, retrying transient failures with the
// EXECUTOR_RETRY_BACKOFF_* backoff.
func (h *ArtifactDriver) Load(ctx context.Context, inputArtifact *wfv1.Artifact, path string) error {
	return waitutil.Backoff(retry.ExecutorRetry(ctx), func() (bool, error) {
		statusCode, err := h.load(ctx, inputArtifact, path)
		return err == nil || !isTransientErr(ctx, statusCode, err), err
	})
}

// load reads the artifact once, into a new file at path. The returned status
// code is 0 if no response was received.
func (h *ArtifactDriver) load(ctx context.Context, inputArtifact *wfv1.Artifact, path string) (int, error) {
	lf, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	defer func() {
		_ = lf.Close()
	}()
	res, err := h.retrieveContent(ctx, inputArtifact)
	if err != nil {
		return res.StatusCode, err
	}
	defer func() {
		_ = res.Body.Close()
	}()
	_, err = io.Copy(lf, res.Body)
	return res.StatusCode, err
}

func (h *ArtifactDriver) OpenStream(ctx context.Context, inputArtifact *wfv1.Artifact) (io.ReadCloser, error) {
	res, err := h.retrieveContent(ctx, inputArtifact)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

// buildPutRequest constructs the PUT request for the artifact's Artifactory or
// HTTP destination, applying auth and headers. Exactly one of the two locations
// must be set; both or neither is a configuration error.
func (h *ArtifactDriver) buildPutRequest(ctx context.Context, body io.Reader, outputArtifact *wfv1.Artifact) (*http.Request, string, error) {
	switch {
	case outputArtifact.Artifactory != nil && outputArtifact.HTTP == nil:
		url := outputArtifact.Artifactory.URL
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, body)
		if err != nil {
			return nil, "", redactErr(err)
		}
		req.SetBasicAuth(h.Username, h.Password)
		return req, url, nil
	case outputArtifact.Artifactory == nil && outputArtifact.HTTP != nil:
		url := outputArtifact.HTTP.URL
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, body)
		if err != nil {
			return nil, "", redactErr(err)
		}
		for _, header := range outputArtifact.HTTP.Headers {
			req.Header.Add(header.Name, header.Value)
		}
		h.setAuth(req)
		return req, url, nil
	default:
		return nil, "", errors.InternalErrorf("Either Artifactory or HTTP artifact needs to be configured")
	}
}

// doPutRequest sends req and fails on a non-2xx response. what describes the
// operation in error messages, e.g. "saving file /tmp/x" or "saving stream".
// The returned status code is 0 if no response was received.
func (h *ArtifactDriver) doPutRequest(req *http.Request, url, what string) (int, error) {
	res, err := h.Client.Do(req)
	if err != nil {
		return 0, redactErr(err)
	}
	defer func() {
		_ = res.Body.Close()
	}()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return res.StatusCode, errors.InternalErrorf("%s to %s failed with reason: %s", what, redact(url), res.Status)
	}
	return res.StatusCode, nil
}

// isTransientErr reports whether a failed request is worth retrying: a 408,
// 429 or 5xx response, or an error util/errors classifies as transient (network
// errors and TRANSIENT_ERROR_PATTERN matches).
func isTransientErr(ctx context.Context, statusCode int, err error) bool {
	if statusCode == http.StatusRequestTimeout || statusCode == http.StatusTooManyRequests || (statusCode >= 500 && statusCode < 600) {
		logging.RequireLoggerFromContext(ctx).WithError(err).Info(ctx, "Transient error")
		return true
	}
	return errutil.IsTransientErr(ctx, err)
}

// Save writes the artifact to the URL, retrying transient failures with the
// EXECUTOR_RETRY_BACKOFF_* backoff.
func (h *ArtifactDriver) Save(ctx context.Context, path string, outputArtifact *wfv1.Artifact) error {
	cleanPath := filepath.Clean(path)
	attempts := 0
	err := waitutil.Backoff(retry.ExecutorRetry(ctx), func() (bool, error) {
		attempts++
		f, err := os.Open(cleanPath)
		if err != nil {
			return true, err
		}
		// http.Client.Do closes the request body once the request is sent; this
		// closes f where it never is, or where the body is http.NoBody. A second
		// Close is harmless.
		defer func() {
			_ = f.Close()
		}()
		info, err := f.Stat()
		if err != nil {
			return true, err
		}
		size := info.Size()
		// An empty file must use http.NoBody, since a zero ContentLength with a
		// non-nil Body means unknown.
		var body io.Reader = http.NoBody
		if size > 0 {
			body = f
		}
		req, url, err := h.buildPutRequest(ctx, body, outputArtifact)
		if err != nil {
			return true, err
		}
		if size > 0 {
			// http.NewRequest only infers the length of in-memory bodies, so without
			// this the file is sent chunked, which some servers (e.g. S3 pre-signed
			// URLs) reject. The length comes from Stat, as in the S3 driver, so a
			// pseudo-file whose Stat size is wrong (procfs, sysfs) won't upload
			// correctly.
			req.ContentLength = size
			// we set the GetBody func of the request in order to enable following 307 POST/PUT redirects, needed e.g. for webHDFS
			req.GetBody = func() (io.ReadCloser, error) {
				return os.Open(cleanPath)
			}
		}
		statusCode, err := h.doPutRequest(req, url, fmt.Sprintf("saving file %s", path))
		return err == nil || !isTransientErr(ctx, statusCode, err), err
	})
	if err != nil {
		return fmt.Errorf("failed after %d attempt(s): %w", attempts, err)
	}
	return nil
}

// SaveStream saves an artifact from an io.Reader to HTTP URL
//
// By default req.GetBody is not set: reader is a one-shot io.Reader that cannot be
// reopened, so a 307/308 redirect (e.g. webHDFS) cannot be followed with a re-sent
// body and surfaces as a request error. Destinations that need redirect support can
// set HTTP.SaveStreamViaFile to buffer the stream to a temp file and delegate to Save,
// which sets GetBody.
func (h *ArtifactDriver) SaveStream(ctx context.Context, reader io.Reader, outputArtifact *wfv1.Artifact) error {
	if outputArtifact.HTTP != nil && outputArtifact.HTTP.SaveStreamViaFile {
		return common.SaveStreamViaTempFile(reader, "http-upload-*", func(path string) error {
			return h.Save(ctx, path, outputArtifact)
		})
	}
	req, url, err := h.buildPutRequest(ctx, reader, outputArtifact)
	if err != nil {
		return err
	}
	_, err = h.doPutRequest(req, url, "saving stream")
	return err
}

// Delete is unsupported for the http artifacts
func (h *ArtifactDriver) Delete(ctx context.Context, s *wfv1.Artifact) error {
	return common.ErrDeleteNotSupported
}

func (h *ArtifactDriver) ListObjects(ctx context.Context, artifact *wfv1.Artifact) ([]string, error) {
	return nil, fmt.Errorf("ListObjects is currently not supported for this artifact type, but it will be in a future version")
}

func (h *ArtifactDriver) IsDirectory(ctx context.Context, artifact *wfv1.Artifact) (bool, error) {
	return false, errors.New(errors.CodeNotImplemented, "IsDirectory currently unimplemented for http")
}

// redact replaces everything after the first "?" in s, a URL or a message that
// quotes one. The query of a pre-signed URL grants access to the object, so it
// must not reach an error, which ends up in logs and node messages. Any query is
// dropped, since each storage provider names its signature parameter differently.
func redact(s string) string {
	if before, _, found := strings.Cut(s, "?"); found {
		return before + "?REDACTED"
	}
	return s
}

// redactErr redacts the URL that net/http puts in the error from building or
// sending a request.
func redactErr(err error) error {
	if urlErr, ok := stderrors.AsType[*neturl.Error](err); ok {
		urlErr.URL = redact(urlErr.URL)
		// A redirect to a URL that can't be parsed is quoted in the cause. Other
		// causes keep their type, which decides whether the request is retried.
		if cause := urlErr.Err.Error(); strings.Contains(cause, "?") {
			urlErr.Err = stderrors.New(redact(cause))
		}
	}
	return err
}
