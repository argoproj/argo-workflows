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
)

const loginSuccessPage = `<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Argo Workflows</title></head>
<body style="font-family: sans-serif; text-align: center; margin-top: 4em">
<h1>You're logged in</h1><p>You can close this window and return to the terminal.</p>
</body></html>`

const (
	// tokenCheckTimeout bounds the call that checks a token before it is saved.
	tokenCheckTimeout = 30 * time.Second
	// preflightTimeout bounds the preflight check on /oauth2/redirect.
	preflightTimeout = 15 * time.Second
	// maxPastedBytes bounds input read from non-terminal stdin during --paste.
	maxPastedBytes = 64 * 1024
)

// openBrowser is a variable so that tests can replace it.
var openBrowser = func(u string) {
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
The login must finish within 3 minutes: the login state cookie expires 3 minutes after opening /oauth2/redirect (it is read at /oauth2/callback before the confirmation page), and the CLI waits up to 3 minutes including clicking to confirm.

With --paste, the browser login ends on the User Info page of the UI instead, where you can click "Copy to clipboard" and paste at the prompt.
Use --paste when your browser runs on a different machine, for example over SSH, or with an Argo Server older than v4.2, and add --no-browser to only print the login URL.

The CLI saves the token for the server given by --argo-server, --argo-base-href and --secure, so pass the same flags on later commands.
If you don't have a kubeconfig, also set ARGO_NAMESPACE (or pass -n/--namespace) on later commands.
Later commands for that server use the saved token when neither ARGO_TOKEN nor explicit CLI credential/kubeconfig flags (--token, --username, --password, --kubeconfig, --context, --user, --cluster) are set.
"argo auth token" prints it, so other tools can use it too.`,
		Example: `# Log in with your browser
  argo auth login --argo-server argo.example.com:443

# Run a command without a kubeconfig
  KUBECONFIG=/dev/null ARGO_NAMESPACE=argo argo list --argo-server argo.example.com:443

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
				payload, err = pasteLogin(server, !noBrowser, cmd.InOrStdin(), cmd.ErrOrStderr())
			} else {
				payload, err = browserLogin(ctx, server, !noBrowser, clilogin.LoginTimeout, cmd.ErrOrStderr())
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
	ctx, apiClient, err := client.NewAPIClientWithAuth(ctx, token)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, tokenCheckTimeout)
	defer cancel()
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

func showLoginURL(loginURL string, launch bool, stderr io.Writer) {
	if launch {
		openBrowser(loginURL)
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
	params, err := session.Params(fmt.Sprintf("http://%s%s", listener.Addr(), clilogin.CallbackPath))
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
	mux.HandleFunc(clilogin.CallbackPath, func(w http.ResponseWriter, r *http.Request) {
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

	showLoginURL(loginURL, launch, stderr)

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
	httpClient, headers, err := client.NewHTTPClient(func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	})
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, loginURL, nil)
	if err != nil {
		return err
	}
	req.Header = headers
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
		if loc, locErr := resp.Location(); locErr == nil {
			if oauthState := loc.Query().Get("state"); oauthState != "" {
				for _, c := range resp.Cookies() {
					if c.Name == oauthState && !clilogin.IsCookieValue(c.Value) {
						return errors.New("the Argo Server ignored the CLI login parameters (requires Argo Workflows v4.2+): use 'argo auth login --paste' instead")
					}
				}
			}
		}
	}
	return nil
}

// pasteLogin sends you to the UI's User Info page, then reads the token you paste.
func pasteLogin(server string, launch bool, stdin io.Reader, stderr io.Writer) (*clilogin.Payload, error) {
	userInfoPath := path.Join("/", client.ArgoServerOpts.Path, "userinfo")
	showLoginURL(server+"/oauth2/redirect?"+url.Values{"redirect": {userInfoPath}}.Encode(), launch, stderr)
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

// looksLikeEnvAssignment reports whether line is a shell variable assignment
// (such as "export ARGO_SERVER='...'" or "KUBECONFIG=/dev/null") rather than a bare token.
func looksLikeEnvAssignment(line string) bool {
	s := strings.TrimSpace(line)
	s = strings.TrimSpace(strings.TrimPrefix(s, "export "))
	name, _, ok := strings.Cut(s, "=")
	if !ok || name == "" {
		return false
	}
	return !strings.ContainsAny(name, " \t:")
}

// isIgnorableLine reports whether a pasted line should be skipped while waiting
// for an ARGO_TOKEN= line or a bare token.
func isIgnorableLine(line string) bool {
	s := strings.TrimSpace(line)
	if s == "" || strings.HasPrefix(s, "#") {
		return true
	}
	if _, isToken := cutArgoTokenAssignment(s); isToken {
		return false
	}
	return looksLikeEnvAssignment(s)
}

// normalizeToken accepts a token or an ARGO_TOKEN= line copied by the UI's
// User Info "Copy to clipboard" button, with or without quotes and `Bearer `.
func normalizeToken(s string) (string, error) {
	if after, ok := cutArgoTokenAssignment(strings.TrimSpace(s)); ok {
		s = after
	}
	s = strings.TrimSpace(s)
	s = strings.Trim(s, `'"`)
	s = strings.TrimSpace(s)
	if s == "" || s == "Bearer" {
		return "", errors.New("no token was pasted")
	}
	if !strings.HasPrefix(s, "Bearer ") {
		s = "Bearer " + s
	}
	rest := strings.TrimSpace(strings.TrimPrefix(s, "Bearer "))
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
		var fallback string
		for scanner.Scan() {
			line := scanner.Text()
			if _, isToken := cutArgoTokenAssignment(line); isToken {
				return line, nil
			}
			if fallback == "" && !isIgnorableLine(line) {
				fallback = line
			}
		}
		if err := scanner.Err(); err != nil {
			return "", fmt.Errorf("failed to read the token: %w", err)
		}
		return fallback, nil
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

	finish := func(s string) string {
		drainTerminalInput(f)
		_, _ = fmt.Fprint(stderr, "\r\n")
		return s
	}

	var line []byte
	var fallback string
	buf := make([]byte, 4096)
	for {
		n, err := f.Read(buf)
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(line) > 0 {
					s := string(line)
					if _, isToken := cutArgoTokenAssignment(s); isToken {
						return finish(s), nil
					}
					if fallback == "" && !isIgnorableLine(s) {
						fallback = s
					}
				}
				if fallback != "" {
					return finish(fallback), nil
				}
			}
			return "", err
		}
		for i, c := range buf[:n] {
			switch c {
			case '\r', '\n':
				s := string(line)
				line = line[:0]
				if _, isToken := cutArgoTokenAssignment(s); isToken {
					return finish(s), nil
				}
				if !isIgnorableLine(s) && fallback == "" {
					fallback = s
				}
				if fallback != "" && i == n-1 && !hasPendingTerminalInput(f) {
					return finish(fallback), nil
				}
			case 3: // Ctrl-C
				_, _ = fmt.Fprint(stderr, "\r\n")
				return "", errors.New("interrupted")
			case 4: // Ctrl-D
				if len(line) > 0 {
					s := string(line)
					if _, isToken := cutArgoTokenAssignment(s); isToken {
						return finish(s), nil
					}
					if !isIgnorableLine(s) && fallback == "" {
						fallback = s
					}
				}
				if fallback != "" {
					return finish(fallback), nil
				}
				_, _ = fmt.Fprint(stderr, "\r\n")
				return "", nil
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
