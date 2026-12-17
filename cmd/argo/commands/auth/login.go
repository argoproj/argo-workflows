package auth

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/pkg/browser"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/argoproj/argo-workflows/v4/cmd/argo/commands/client"
	infopkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/info"
	"github.com/argoproj/argo-workflows/v4/util/auth/clilogin"
	"github.com/argoproj/argo-workflows/v4/util/tls"
)

const loginSuccessPage = `<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Argo Workflows</title></head>
<body style="font-family: sans-serif; text-align: center; margin-top: 4em">
<h1>You're logged in</h1><p>You can close this window and return to the terminal.</p>
</body></html>`

const (
	// defaultLoginTimeout matches the Argo Server's 3-minute login state cookie.
	defaultLoginTimeout = 3 * time.Minute
	// tokenCheckTimeout bounds the call that checks a token before it is saved.
	tokenCheckTimeout = 30 * time.Second
	// preflightTimeout bounds the preflight check on /oauth2/redirect.
	preflightTimeout = 15 * time.Second
	// maxPastedBytes bounds input read from non-terminal stdin during --paste.
	maxPastedBytes = 64 * 1024
)

// openBrowser is a variable so that tests can replace it.
var openBrowser = func(_ context.Context, u string) {
	// Keep stdout for the login result: Chrome on Linux prints a message there.
	browser.Stdout = os.Stderr
	// OpenURL waits for the opener to exit, which xdg-open may not do until the
	// browser closes.
	go func() { _ = browser.OpenURL(u) }()
}

func NewLoginCommand() *cobra.Command {
	var (
		paste     bool
		noBrowser bool
	)
	command := &cobra.Command{
		Use:   "login",
		Short: "Log in to an Argo Server that uses SSO",
		Long: `Log in to an Argo Server that uses SSO, and save the token for later commands.

By default, the CLI opens your browser at the Argo Server's SSO login page and listens on a loopback port for the result.
After you sign in and confirm CLI access in the browser, the Argo Server sends the token encrypted to a key that only this command holds.
This also signs your browser into the Argo UI.
The login must finish within 3 minutes, before the login state cookie expires.

With --paste, the browser login ends on the User Info page of the UI instead, where you can click "Copy to clipboard" and paste at the prompt.
Use --paste when your browser runs on a different machine, for example over SSH, or with an Argo Server older than v4.2, and add --no-browser to only print the login URL.

The CLI saves the token for the server given by --argo-server, --argo-base-href and --secure, so pass the same flags on later commands.
Later commands for that server use the saved token when neither explicit credential/kubeconfig flags (--token, --username, --password, --kubeconfig, --context, --user, --cluster) nor ARGO_TOKEN are set.
"argo auth token" prints it, so other tools can use it too.`,
		Example: `# Log in with your browser
  argo auth login --argo-server argo.example.com:443

# Log in from a machine without a browser
  argo auth login --argo-server argo.example.com:443 --paste --no-browser

# Use the saved token with another tool
  curl -H "Authorization: $(argo auth token --argo-server argo.example.com:443)" https://argo.example.com/api/v1/userinfo`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			server, err := requireServerKey("login")
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var payload *clilogin.Payload
			if paste {
				payload, err = pasteLogin(ctx, server, !noBrowser, cmd.InOrStdin(), cmd.ErrOrStderr())
			} else {
				payload, err = browserLogin(ctx, server, !noBrowser, defaultLoginTimeout, cmd.ErrOrStderr())
			}
			if err != nil {
				return err
			}
			user, err := checkToken(ctx, payload.Token)
			if err != nil {
				return err
			}
			if err = client.SaveToken(ctx, server, client.StoredToken{Token: payload.Token, Expiry: payload.Expiry}); err != nil {
				return fmt.Errorf("failed to save the token: %w", err)
			}
			msg := fmt.Sprintf("Logged in to %s as %s", server, user)
			if !payload.Expiry.IsZero() {
				msg += fmt.Sprintf(" until %s", payload.Expiry.Local().Format(time.RFC1123))
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), msg)
			return err
		},
	}
	command.Flags().BoolVar(&paste, "paste", false, "Paste the token from the UI instead of receiving it on a loopback port")
	command.Flags().BoolVar(&noBrowser, "no-browser", false, "Print the login URL without opening a browser")
	return command
}

// checkToken asks the Argo Server who the token belongs to, so that a bad token
// is never saved. It only accepts SSO tokens: on a server that also allows the
// `server` auth mode, any other value would pass as the server's identity.
func checkToken(ctx context.Context, token string) (string, error) {
	if !strings.HasPrefix(token, clilogin.TokenPrefix) {
		return "", fmt.Errorf("that isn't an Argo Server SSO token, which starts with %q", clilogin.TokenPrefix)
	}
	ctx, cancel := context.WithTimeout(ctx, tokenCheckTimeout)
	defer cancel()
	ctx, apiClient, err := client.NewAPIClientWithAuth(ctx, token)
	if err != nil {
		return "", err
	}
	infoClient, err := apiClient.NewInfoServiceClient()
	if err != nil {
		return "", err
	}
	info, err := infoClient.GetUserInfo(ctx, &infopkg.GetUserInfoRequest{})
	if err != nil {
		return "", fmt.Errorf("the Argo Server rejected the token: %w", err)
	}
	return ssoUser(info)
}

// ssoUser names the user in a GetUserInfo response, and fails unless the
// Argo Server authenticated the request with an SSO token. A server without SSO
// answers any token in `server` mode, with an empty response.
func ssoUser(info *infopkg.GetUserInfoResponse) (string, error) {
	if info.Issuer != clilogin.TokenIssuer {
		return "", errors.New("the Argo Server didn't accept the token as an SSO login: check that it runs with --auth-mode=sso")
	}
	return cmp.Or(info.Email, info.Name, info.Subject, "unknown user"), nil
}

func showLoginURL(ctx context.Context, loginURL string, launch bool, stderr io.Writer) {
	if launch {
		openBrowser(ctx, loginURL)
		_, _ = fmt.Fprintf(stderr, "Opening your browser. If it doesn't open, visit this URL:\n\n  %s\n\n", loginURL)
		return
	}
	_, _ = fmt.Fprintf(stderr, "Visit this URL to log in:\n\n  %s\n\n", loginURL)
}

// browserLogin runs the loopback flow described in package clilogin.
func browserLogin(ctx context.Context, server string, launch bool, timeout time.Duration, stderr io.Writer) (*clilogin.Payload, error) {
	// The callback handler and this goroutine both write to stderr.
	stderr = &lockedWriter{w: stderr}
	session, err := clilogin.NewSession()
	if err != nil {
		return nil, err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("failed to listen on a loopback port (try --paste): %w", err)
	}
	params, err := session.Params(fmt.Sprintf("http://%s/callback", listener.Addr()))
	if err != nil {
		_ = listener.Close()
		return nil, err
	}

	loginURL := server + "/oauth2/redirect?" + params.Encode()
	if err := preflightCLILogin(ctx, loginURL); err != nil {
		_ = listener.Close()
		return nil, err
	}

	results := make(chan *clilogin.Payload, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		payload, err := session.Open(r.URL.Query())
		if err != nil {
			// Keep waiting: this may be a stray request rather than our login.
			_, _ = fmt.Fprintf(stderr, "Ignored a login callback: %v\n", err)
			http.Error(w, "Login failed: "+err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, loginSuccessPage)
		select {
		case results <- payload:
		default:
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(listener) }()
	defer func() {
		// Shutdown lets the success page finish sending.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	showLoginURL(ctx, loginURL, launch, stderr)

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case payload := <-results:
		return payload, nil
	case <-timer.C:
		return nil, fmt.Errorf("timed out after %s waiting for the browser login: make sure you clicked to confirm in your browser, use --paste if your browser runs on another machine, and check that the Argo Server runs v4.2+ with --auth-mode=sso", timeout)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// preflightCLILogin checks that the Argo Server's /oauth2/redirect endpoint has
// SSO enabled and recognizes the CLI handoff parameters before opening a browser
// and waiting on the loopback port.
func preflightCLILogin(ctx context.Context, loginURL string) error {
	httpClient, err := newLoginHTTPClient()
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, loginURL, nil)
	if err != nil {
		return err
	}
	for _, kv := range client.ArgoServerOpts.Headers {
		key, value, found := strings.Cut(kv, ":")
		if !found || key == "" {
			return fmt.Errorf("additional headers must be colon(:)-separated: %s", kv)
		}
		req.Header.Add(key, strings.TrimSpace(value))
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to reach the Argo Server: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusNotImplemented:
		return errors.New("the Argo Server does not have SSO enabled (HTTP 501): check that it runs with --auth-mode=sso")
	case http.StatusBadRequest:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := strings.TrimSpace(string(body))
		if msg != "" {
			return fmt.Errorf("the Argo Server rejected the CLI login request: %s", msg)
		}
		return errors.New("the Argo Server rejected the CLI login request (HTTP 400)")
	case http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect:
		// Pre-v4.2 Argo Servers ignore cli_* parameters, set the OAuth state
		// cookie to baseHRef instead of "cli.<request>", and redirect to the IdP
		// with state=<cookie name>.
		if loc, parseErr := url.Parse(resp.Header.Get("Location")); parseErr == nil {
			if oauthState := loc.Query().Get("state"); oauthState != "" {
				for _, c := range resp.Cookies() {
					if c.Name == oauthState && !strings.HasPrefix(c.Value, clilogin.CookiePrefix) {
						return errors.New("the Argo Server ignored the CLI login parameters (requires Argo Workflows v4.2+): use 'argo auth login --paste' instead")
					}
				}
			}
		}
	}
	return nil
}

func newLoginHTTPClient() (*http.Client, error) {
	if client.ArgoServerOpts.HTTP1Client != nil {
		c := *client.ArgoServerOpts.HTTP1Client
		c.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		return &c, nil
	}
	clientCert, clientKey := client.ExplicitClientCertAndKey()
	if (clientCert == "") != (clientKey == "") {
		return nil, errors.New("--client-certificate and --client-key must be provided together")
	}
	tlsConfig, err := tls.GetClientTLSConfig(
		clientCert,
		clientKey,
		client.ExplicitCertificateAuthority(),
		client.ArgoServerOpts.InsecureSkipVerify,
	)
	if err != nil {
		return nil, err
	}
	proxy := http.ProxyFromEnvironment
	if rawProxy := client.ExplicitProxyURL(); rawProxy != "" {
		proxyURL, parseErr := url.Parse(rawProxy)
		if parseErr != nil {
			return nil, parseErr
		}
		proxy = http.ProxyURL(proxyURL)
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:             proxy,
			TLSClientConfig:   tlsConfig,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// pasteLogin sends you to the UI's User Info page, then reads the token you paste.
func pasteLogin(ctx context.Context, server string, launch bool, stdin io.Reader, stderr io.Writer) (*clilogin.Payload, error) {
	userInfoPath := path.Join("/", client.ArgoServerOpts.Path, "userinfo")
	showLoginURL(ctx, server+"/oauth2/redirect?"+url.Values{"redirect": {userInfoPath}}.Encode(), launch, stderr)
	_, _ = fmt.Fprint(stderr, "After you log in, click \"Copy to clipboard\" on the User Info page and paste here: ")
	pasted, err := readSecret(stdin, stderr)
	if err != nil {
		return nil, err
	}
	token, err := normalizeToken(pasted)
	if err != nil {
		return nil, err
	}
	return &clilogin.Payload{Token: token}, nil
}

func cutArgoTokenAssignment(line string) (string, bool) {
	line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
	return strings.CutPrefix(line, "ARGO_TOKEN=")
}

// isIgnorableSnippetLine reports whether line is surrounding boilerplate from
// the UI's "Copy to clipboard" snippet rather than the token itself.
func isIgnorableSnippetLine(line string) bool {
	s := strings.TrimSpace(line)
	if s == "" || strings.HasPrefix(s, "#") {
		return true
	}
	if _, isToken := cutArgoTokenAssignment(s); isToken {
		return false
	}
	s = strings.TrimSpace(strings.TrimPrefix(s, "export "))
	for _, prefix := range []string{
		"ARGO_SERVER=",
		"ARGO_HTTP1=",
		"ARGO_SECURE=",
		"ARGO_BASE_HREF=",
		"ARGO_NAMESPACE=",
		"ARGO_INSECURE_SKIP_VERIFY=",
		"ARGO_INSTANCEID=",
		"KUBECONFIG=",
	} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

// normalizeToken accepts either a single token/export line or the multi-line
// snippet copied by the UI's User Info "Copy to clipboard" button, with or
// without quotes and the `Bearer ` prefix.
func normalizeToken(s string) (string, error) {
	for line := range strings.SplitSeq(s, "\n") {
		if after, ok := cutArgoTokenAssignment(strings.TrimSpace(line)); ok {
			s = after
			break
		}
	}
	s = strings.TrimSpace(s)
	s = strings.Trim(s, `'"`)
	s = strings.TrimSpace(s)
	if s == "" || s == "Bearer" || s == "Basic" {
		return "", errors.New("no token was pasted")
	}
	if !strings.HasPrefix(s, "Bearer ") && !strings.HasPrefix(s, "Basic ") {
		s = "Bearer " + s
	}
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(s, "Bearer "), "Basic "))
	if rest == "" || strings.ContainsAny(rest, " \t\r\n") {
		return "", errors.New("that doesn't look like an Argo token")
	}
	return s, nil
}

// readSecret reads a pasted token or User Info snippet without echoing it. On a
// terminal it reads in raw mode, because canonical mode truncates long lines
// (macOS limits a line to 1024 bytes) and SSO tokens can be longer.
func readSecret(stdin io.Reader, stderr io.Writer) (string, error) {
	f, ok := stdin.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		scanner := bufio.NewScanner(io.LimitReader(stdin, maxPastedBytes))
		scanner.Buffer(make([]byte, 4096), maxPastedBytes)
		for scanner.Scan() {
			line := scanner.Text()
			if isIgnorableSnippetLine(line) {
				continue
			}
			return line, nil
		}
		if err := scanner.Err(); err != nil {
			return "", fmt.Errorf("failed to read the token: %w", err)
		}
		return "", nil
	}
	return readSecretTerminal(f, stderr)
}

func readSecretTerminal(f *os.File, stderr io.Writer) (string, error) {
	fd := int(f.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	defer func() { _ = term.Restore(fd, state) }()

	var line []byte
	buf := make([]byte, 4096)
	for {
		n, err := f.Read(buf)
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) > 0 && !isIgnorableSnippetLine(string(line)) {
				_, _ = fmt.Fprint(stderr, "\r\n")
				return string(line), nil
			}
			return "", err
		}
		for _, c := range buf[:n] {
			switch c {
			case '\r', '\n':
				s := string(line)
				line = line[:0]
				if isIgnorableSnippetLine(s) {
					continue
				}
				drainTerminalInput(f)
				_, _ = fmt.Fprint(stderr, "\r\n")
				return s, nil
			case 3: // Ctrl-C
				_, _ = fmt.Fprint(stderr, "\r\n")
				return "", errors.New("interrupted")
			case 4: // Ctrl-D
				if len(line) == 0 {
					_, _ = fmt.Fprint(stderr, "\r\n")
					return "", nil
				}
				s := string(line)
				if !isIgnorableSnippetLine(s) {
					_, _ = fmt.Fprint(stderr, "\r\n")
					return s, nil
				}
				line = line[:0]
			case 8, 127: // Backspace
				if len(line) > 0 {
					line = line[:len(line)-1]
				}
			default:
				line = append(line, c)
			}
		}
	}
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
