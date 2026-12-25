package http1

import (
	"bufio"
	"bytes"
	"context"
	cryptotls "crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/argoproj/argo-workflows/v4/util/flatten"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/tls"
)

// Facade provides a adapter from GRPC interface, but uses HTTP to send the messages.
// Errors are extracted from message body and returned as GRPC status errors.
type Facade struct {
	baseURL       string
	authorization string
	headers       []string
	httpClient    *http.Client
	proxy         func(*http.Request) (*url.URL, error)
	tlsConfig     *cryptotls.Config
}

type FacadeConfig struct {
	BaseURL            string
	Authorization      string
	InsecureSkipVerify bool
	Headers            []string
	HTTPClient         *http.Client
	Proxy              func(*http.Request) (*url.URL, error)
	ClientCert         string
	ClientKey          string
	CACert             string
}

func NewFacade(config FacadeConfig) (Facade, error) {
	var tlsConfig *cryptotls.Config
	if config.HTTPClient == nil {
		var err error
		tlsConfig, err = tls.GetClientTLSConfig(config.ClientCert, config.ClientKey, config.CACert, config.InsecureSkipVerify)
		if err != nil {
			return Facade{}, err
		}
	}
	return Facade{
		baseURL:       config.BaseURL,
		authorization: config.Authorization,
		headers:       config.Headers,
		httpClient:    config.HTTPClient,
		proxy:         config.Proxy,
		tlsConfig:     tlsConfig,
	}, nil
}

// NewHTTPClient builds an *http.Client using the same TLS, proxy, and custom
// HTTPClient settings as Facade.
func NewHTTPClient(config FacadeConfig, checkRedirect func(*http.Request, []*http.Request) error) (*http.Client, error) {
	f, err := NewFacade(config)
	if err != nil {
		return nil, err
	}
	return newHTTPClient(f.httpClient, f.tlsConfig, f.proxyFunc(), true, checkRedirect), nil
}

func newHTTPClient(httpClient *http.Client, tlsConfig *cryptotls.Config, proxy func(*http.Request) (*url.URL, error), disableKeepAlives bool, checkRedirect func(*http.Request, []*http.Request) error) *http.Client {
	if httpClient != nil {
		if checkRedirect == nil {
			return httpClient
		}
		c := *httpClient
		c.CheckRedirect = checkRedirect
		return &c
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:             proxy,
			TLSClientConfig:   tlsConfig,
			DisableKeepAlives: disableKeepAlives,
		},
		CheckRedirect: checkRedirect,
	}
}

func (h Facade) proxyFunc() func(*http.Request) (*url.URL, error) {
	if h.proxy != nil {
		return h.proxy
	}
	return http.ProxyFromEnvironment
}

func (h Facade) Get(ctx context.Context, in, out any, path string) error {
	return h.do(ctx, in, out, "GET", path)
}

func (h Facade) Put(ctx context.Context, in, out any, path string) error {
	return h.do(ctx, in, out, "PUT", path)
}

func (h Facade) Post(ctx context.Context, in, out any, path string) error {
	return h.do(ctx, in, out, "POST", path)
}

func (h Facade) Delete(ctx context.Context, in, out any, path string) error {
	return h.do(ctx, in, out, "DELETE", path)
}

func (h Facade) PostFile(ctx context.Context, path, fieldName, filename string, content io.Reader, out any) error {
	log := logging.RequireLoggerFromContext(ctx)
	headers, err := ParseHeaders(h.headers)
	if err != nil {
		return err
	}
	u := h.baseURL + path
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, pr)
	if err != nil {
		return err
	}
	req.Header = headers
	req.Header.Set("Authorization", h.authorization)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	log.WithFields(logging.Fields{"url": u, "filename": filename}).Debug(ctx, "curl -X POST -F")
	client, err := h.client(req, true)
	if err != nil {
		return err
	}
	// A followed redirect can resend the Authorization header over plain HTTP, and never resends the file.
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	done := make(chan struct{})
	go func() {
		defer close(done)
		pw.CloseWithError(writeMultipartFile(mw, fieldName, filename, content))
	}()
	defer func() {
		// Closing pr before the response is drained makes the transport fail the body read and drop the connection, losing the response.
		_ = pr.Close()
		<-done
	}()
	resp, err := noRedirect.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func writeMultipartFile(mw *multipart.Writer, fieldName, filename string, content io.Reader) error {
	part, err := mw.CreateFormFile(fieldName, filename)
	if err != nil {
		return err
	}
	if _, err := io.Copy(part, content); err != nil {
		return err
	}
	return mw.Close()
}

func (h Facade) EventStreamReader(ctx context.Context, in any, path string) (*bufio.Reader, error) {
	log := logging.RequireLoggerFromContext(ctx)
	method := "GET"
	u, err := h.url(method, path, in)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	headers, err := ParseHeaders(h.headers)
	if err != nil {
		return nil, err
	}
	req.Header = headers
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", h.authorization)
	log.WithField("url", u).Debug(ctx, "curl -H 'Accept: text/event-stream' -H 'Authorization: ******'")
	client, err := h.client(req, false)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	err = errFromResponse(resp)
	if err != nil {
		resp.Body.Close()
		return nil, err
	}
	return bufio.NewReader(resp.Body), nil
}

func (h Facade) do(ctx context.Context, in any, out any, method string, path string) error {
	log := logging.RequireLoggerFromContext(ctx)
	var data []byte
	if method != "GET" && method != "DELETE" {
		var err error
		data, err = json.Marshal(in)
		if err != nil {
			return err
		}
	}
	u, err := h.url(method, path, in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(data))
	if err != nil {
		return err
	}
	headers, err := ParseHeaders(h.headers)
	if err != nil {
		return err
	}
	req.Header = headers
	req.Header.Set("Authorization", h.authorization)
	log.WithFields(logging.Fields{"url": u, "method": method, "data": string(data)}).Debug(ctx, "curl -X")
	client, err := h.client(req, true)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	err = errFromResponse(resp)
	if err != nil {
		return err
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (h Facade) client(req *http.Request, disableKeepAlives bool) (*http.Client, error) {
	proxyURL, err := h.proxyFunc()(req)
	if err != nil {
		return nil, err
	}
	return newHTTPClient(h.httpClient, h.tlsConfig, http.ProxyURL(proxyURL), disableKeepAlives, nil), nil
}

func (h Facade) url(method, path string, in any) (*url.URL, error) {
	query := url.Values{}
	for s, v := range flatten.Flatten(in) {
		x := "{" + s + "}"
		if strings.Contains(path, x) {
			path = strings.Replace(path, x, v, 1)
		} else if method == "GET" || method == "DELETE" {
			query.Set(s, v)
		}
	}
	// remove any that were not provided
	path = regexp.MustCompile("{[^}]*}").ReplaceAllString(path, "")
	return url.Parse(h.baseURL + path + "?" + query.Encode())
}

func errFromResponse(r *http.Response) error {
	if r.StatusCode == http.StatusOK {
		return nil
	}
	x := &struct {
		Code    codes.Code `json:"code"`
		Message string     `json:"message"`
	}{}
	if err := json.NewDecoder(r.Body).Decode(x); err == nil {
		return status.Error(x.Code, x.Message)
	}
	return status.Error(codes.Internal, fmt.Sprintf(": %v", r))
}

// ParseHeaders parses colon-separated "Key: Value" header strings.
func ParseHeaders(headerStrings []string) (http.Header, error) {
	headers := http.Header{}
	for _, kv := range headerStrings {
		key, value, found := strings.Cut(kv, ":")
		if !found || key == "" {
			return nil, fmt.Errorf("additional headers must be colon(:)-separated: %s", kv)
		}
		headers.Add(key, value)
	}
	return headers, nil
}
