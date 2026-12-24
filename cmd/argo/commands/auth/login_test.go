package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	"github.com/argoproj/argo-workflows/v4/cmd/argo/commands/client"
	"github.com/argoproj/argo-workflows/v4/pkg/apiclient"
	infopkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/info"
	"github.com/argoproj/argo-workflows/v4/util/auth/clilogin"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// fakeServerBrowser stands in for the browser and the Argo Server: it runs the
// server's half of the handoff and delivers the callback to the CLI.
func fakeServerBrowser(t *testing.T, tamper func(url.Values)) func(string) {
	t.Helper()
	return func(loginURL string) {
		u, err := url.Parse(loginURL)
		require.NoError(t, err)
		assert.Equal(t, "/oauth2/redirect", u.Path)
		request, err := clilogin.ParseRequest(u.Query())
		require.NoError(t, err)
		require.NotNil(t, request)
		location, err := request.Seal(clilogin.Payload{Token: "Bearer v2:abc", Expiry: time.Now().Add(time.Hour)})
		require.NoError(t, err)
		ctx := context.WithoutCancel(t.Context())
		done := make(chan struct{})
		t.Cleanup(func() { <-done })
		go func() {
			defer close(done)
			if tamper != nil {
				bad, _ := url.Parse(location)
				q := bad.Query()
				tamper(q)
				bad.RawQuery = q.Encode()
				resp, err := get(ctx, bad.String())
				if assert.NoError(t, err) {
					_ = resp.Body.Close()
					assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
				}
			}
			resp, err := get(ctx, location)
			if assert.NoError(t, err) {
				_ = resp.Body.Close()
				assert.Equal(t, http.StatusOK, resp.StatusCode)
			}
		}()
	}
}

func stubBrowser(t *testing.T, f func(string)) {
	t.Helper()
	original := openBrowser
	openBrowser = f
	t.Cleanup(func() { openBrowser = original })
}

func useTestConfigHome(t *testing.T, opts apiclient.ArgoServerOpts) {
	t.Helper()
	cfgHome := t.TempDir()
	t.Setenv("HOME", cfgHome)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("AppData", cfgHome)
	original := client.ArgoServerOpts
	client.ArgoServerOpts = opts
	t.Cleanup(func() { client.ArgoServerOpts = original })
}

func TestBrowserLoginIgnoresForgedCallback(t *testing.T) {
	srv, _ := newSSOArgoServer(t, newFakeIDP(t))
	stubBrowser(t, fakeServerBrowser(t, func(q url.Values) { q.Set(clilogin.ResponseParamState, "forged") }))
	var stderr bytes.Buffer
	payload, err := browserLogin(logging.TestContext(t.Context()), srv.URL, true, 10*time.Second, &stderr)
	require.NoError(t, err)
	assert.Equal(t, "Bearer v2:abc", payload.Token)
	assert.Contains(t, stderr.String(), "Ignored a login callback")
}

func TestBrowserLoginTimeout(t *testing.T) {
	srv, _ := newSSOArgoServer(t, newFakeIDP(t))
	stubBrowser(t, func(string) {})
	_, err := browserLogin(logging.TestContext(t.Context()), srv.URL, true, 50*time.Millisecond, &bytes.Buffer{})
	require.ErrorContains(t, err, "--paste")
	require.ErrorContains(t, err, "v4.2+")
}

func TestBrowserLoginPreflight(t *testing.T) {
	t.Run("server without SSO (HTTP 501)", func(t *testing.T) {
		stubBrowser(t, func(string) {
			t.Error("the browser must not open when preflight fails")
		})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotImplemented)
		}))
		t.Cleanup(srv.Close)

		_, err := browserLogin(logging.TestContext(t.Context()), srv.URL, true, 10*time.Second, io.Discard)
		require.ErrorContains(t, err, "does not have SSO enabled")
		require.ErrorContains(t, err, "--auth-mode=sso")
	})

	t.Run("server rejects CLI login request (HTTP 400)", func(t *testing.T) {
		stubBrowser(t, func(string) {
			t.Error("the browser must not open when preflight fails")
		})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "invalid cli_redirect", http.StatusBadRequest)
		}))
		t.Cleanup(srv.Close)

		_, err := browserLogin(logging.TestContext(t.Context()), srv.URL, true, 10*time.Second, io.Discard)
		require.ErrorContains(t, err, "rejected the CLI login request")
		require.ErrorContains(t, err, "invalid cli_redirect")
	})

	t.Run("older Argo Server that ignores cli_* parameters", func(t *testing.T) {
		stubBrowser(t, func(string) {
			t.Error("the browser must not open when preflight fails")
		})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: "oldstate12", Value: "/", HttpOnly: true})
			http.Redirect(w, r, "https://idp.example.com/auth?state=oldstate12", http.StatusFound)
		}))
		t.Cleanup(srv.Close)

		_, err := browserLogin(logging.TestContext(t.Context()), srv.URL, true, 10*time.Second, io.Discard)
		require.ErrorContains(t, err, "v4.2+")
		require.ErrorContains(t, err, "--paste")
	})

	t.Run("forwards --header flags and rejects malformed headers", func(t *testing.T) {
		var gotHeader string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeader = r.Header.Get("X-Proxy-Auth")
			w.WriteHeader(http.StatusNotImplemented)
		}))
		t.Cleanup(srv.Close)

		useTestConfigHome(t, apiclient.ArgoServerOpts{Headers: []string{"X-Proxy-Auth:secret"}})
		err := preflightCLILogin(logging.TestContext(t.Context()), srv.URL+"/oauth2/redirect")
		require.ErrorContains(t, err, "HTTP 501")
		assert.Equal(t, "secret", gotHeader)

		useTestConfigHome(t, apiclient.ArgoServerOpts{Headers: []string{"malformed"}})
		err = preflightCLILogin(logging.TestContext(t.Context()), srv.URL+"/oauth2/redirect")
		require.ErrorContains(t, err, "colon(:)-separated")
	})

	t.Run("TLS server with --certificate-authority", func(t *testing.T) {
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotImplemented)
		}))
		t.Cleanup(tlsSrv.Close)

		caFile := filepath.Join(t.TempDir(), "ca.crt")
		require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw}), 0o600))

		// Without trusting the test CA, preflight fails TLS verification.
		useTestConfigHome(t, apiclient.ArgoServerOpts{})
		err := preflightCLILogin(logging.TestContext(t.Context()), tlsSrv.URL+"/oauth2/redirect")
		require.ErrorContains(t, err, "failed to reach the Argo Server")

		// With --certificate-authority pointing to the test CA, preflight reaches 501.
		root := &cobra.Command{}
		client.AddKubectlFlagsToCmd(root)
		t.Cleanup(func() { client.AddKubectlFlagsToCmd(&cobra.Command{}) })
		require.NoError(t, root.PersistentFlags().Set("certificate-authority", caFile))
		err = preflightCLILogin(logging.TestContext(t.Context()), tlsSrv.URL+"/oauth2/redirect")
		require.ErrorContains(t, err, "HTTP 501")
	})

	t.Run("allows unknown statuses", func(t *testing.T) {
		for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusInternalServerError} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			}))
			t.Cleanup(srv.Close)

			useTestConfigHome(t, apiclient.ArgoServerOpts{})
			require.NoError(t, preflightCLILogin(logging.TestContext(t.Context()), srv.URL+"/oauth2/redirect"))
		}
	})
}

func TestPasteLogin(t *testing.T) {
	useTestConfigHome(t, apiclient.ArgoServerOpts{Path: "/argo/"})

	t.Run("single export line", func(t *testing.T) {
		stubBrowser(t, func(string) {
			t.Error("the browser must not open with --no-browser")
		})
		var stderr bytes.Buffer
		stdin := strings.NewReader("export ARGO_TOKEN='Bearer v2:abc'\n")
		payload, err := pasteLogin("https://argo.example.com/argo", false, stdin, &stderr)
		require.NoError(t, err)
		assert.Equal(t, "Bearer v2:abc", payload.Token)
		assert.True(t, payload.Expiry.IsZero())
		assert.Contains(t, stderr.String(), "https://argo.example.com/argo/oauth2/redirect?redirect=%2Fargo%2Fuserinfo")
	})

	t.Run("full User Info Copy to clipboard snippet with extra env vars", func(t *testing.T) {
		stubBrowser(t, func(string) {
			t.Error("the browser must not open with --no-browser")
		})
		// Exact format copied by ui/src/userinfo/cli-help.tsx plus an unknown env var above ARGO_TOKEN.
		snippet := `export ARGO_SERVER='localhost:8080'
export ARGO_HTTP1=true
export ARGO_SECURE=false
export ARGO_BASE_HREF=
export ARGO_NEW_UI_VAR=future-value
export ARGO_TOKEN='Bearer v2:copied-from-ui'
export ARGO_NAMESPACE=argo ;# or whatever your namespace is
export KUBECONFIG=/dev/null ;# recommended

# check it works:
argo list`
		payload, err := pasteLogin("https://argo.example.com/argo", false, strings.NewReader(snippet), io.Discard)
		require.NoError(t, err)
		assert.Equal(t, "Bearer v2:copied-from-ui", payload.Token)
	})
}

func TestPasteLoginEmpty(t *testing.T) {
	_, err := pasteLogin("https://argo.example.com", false, strings.NewReader(""), &bytes.Buffer{})
	require.Error(t, err)
}

func TestNormalizeToken(t *testing.T) {
	for input, want := range map[string]string{
		"Bearer v2:abc":                       "Bearer v2:abc",
		"v2:abc":                              "Bearer v2:abc",
		"  Bearer v2:abc \n":                  "Bearer v2:abc",
		"'Bearer v2:abc'":                     "Bearer v2:abc",
		"ARGO_TOKEN=\"Bearer v2:abc\"":        "Bearer v2:abc",
		"export ARGO_TOKEN='Bearer v2:abc'":   "Bearer v2:abc",
		"export ARGO_TOKEN='Bearer v2:abc'\r": "Bearer v2:abc",
		"Bearer eyJhbGciOi.k8s.token":         "Bearer eyJhbGciOi.k8s.token",
		"eyJhbGciOi.k8s.token":                "Bearer eyJhbGciOi.k8s.token",
	} {
		t.Run(input, func(t *testing.T) {
			got, err := normalizeToken(input)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
	for _, input := range []string{
		"",
		"   ",
		"''",
		"export ARGO_TOKEN=''",
		"not a token",
		"Bearer ",
		"Bearer v2:has spaces",
		"Basic YWRtaW46cGFzcw==",
		"export ARGO_SERVER='localhost:8080'",
	} {
		t.Run("rejects "+input, func(t *testing.T) {
			_, err := normalizeToken(input)
			require.Error(t, err)
		})
	}
}

func get(ctx context.Context, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	return http.DefaultClient.Do(req)
}

func TestCheckTokenRejectsNonSSOTokens(t *testing.T) {
	for _, token := range []string{"Bearer bad", "Bearer eyJhbGciOi.k8s.token", "Basic YWRtaW46cGFzcw=="} {
		_, err := checkToken(logging.TestContext(t.Context()), token)
		require.ErrorContains(t, err, `isn't an Argo Server SSO token, which starts with "Bearer v2:"`)
	}
}

func TestLoginCommandNeverSavesRejectedToken(t *testing.T) {
	var userInfoHandler http.HandlerFunc
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userInfoHandler(w, r)
	}))
	t.Cleanup(srv.Close)

	useTestConfigHome(t, apiclient.ArgoServerOpts{
		URL:    strings.TrimPrefix(srv.URL, "http://"),
		Secure: false,
		HTTP1:  true,
	})
	runPasteLogin := func(t *testing.T, input string) (string, error) {
		t.Helper()
		cmd := NewLoginCommand()
		cmd.SetArgs([]string{"--paste", "--no-browser"})
		cmd.SetIn(strings.NewReader(input))
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		err := cmd.ExecuteContext(logging.TestContext(t.Context()))
		return out.String(), err
	}

	t.Run("non-SSO token is rejected before hitting server and not saved", func(t *testing.T) {
		userInfoHandler = func(w http.ResponseWriter, r *http.Request) {
			t.Error("server must not be called for non-SSO token")
			http.Error(w, "unexpected call", http.StatusInternalServerError)
		}
		_, err := runPasteLogin(t, "Bearer eyJhbGciOi.k8s.token\n")
		require.ErrorContains(t, err, "isn't an Argo Server SSO token")
		stored, loadErr := client.LoadToken(client.ServerKey())
		require.NoError(t, loadErr)
		assert.Nil(t, stored)
	})

	t.Run("server-rejected SSO token is not saved", func(t *testing.T) {
		userInfoHandler = func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": int(codes.Unauthenticated), "message": "token revoked"})
		}
		_, err := runPasteLogin(t, "Bearer v2:revoked\n")
		require.ErrorContains(t, err, "the Argo Server rejected the token")
		stored, loadErr := client.LoadToken(client.ServerKey())
		require.NoError(t, loadErr)
		assert.Nil(t, stored)
	})

	t.Run("server-mode empty userinfo is not saved", func(t *testing.T) {
		userInfoHandler = func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
		_, err := runPasteLogin(t, "Bearer v2:unverified\n")
		require.ErrorContains(t, err, "didn't accept the token as an SSO login")
		stored, loadErr := client.LoadToken(client.ServerKey())
		require.NoError(t, loadErr)
		assert.Nil(t, stored)
	})

	t.Run("accepted SSO token is saved", func(t *testing.T) {
		userInfoHandler = func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer v2:valid-token", r.Header.Get("Authorization"))
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": clilogin.TokenIssuer, "email": "alice@example.com"})
		}
		out, err := runPasteLogin(t, "Bearer v2:valid-token\n")
		require.NoError(t, err)
		assert.Contains(t, out, "alice@example.com")
		stored, loadErr := client.LoadToken(client.ServerKey())
		require.NoError(t, loadErr)
		require.NotNil(t, stored)
		assert.Equal(t, "Bearer v2:valid-token", stored.Token)
	})
}

func TestLogoutCommand(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	t.Run("requires --argo-server", func(t *testing.T) {
		useTestConfigHome(t, apiclient.ArgoServerOpts{})
		cmd := NewLogoutCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		require.ErrorContains(t, cmd.ExecuteContext(ctx), "--argo-server")
	})

	t.Run("deletes saved token and reports when none is saved", func(t *testing.T) {
		useTestConfigHome(t, apiclient.ArgoServerOpts{URL: "argo.example.com:443", Secure: true})
		require.NoError(t, client.SaveToken(ctx, client.ServerKey(), client.StoredToken{Token: "Bearer v2:abc"}))

		cmd := NewLogoutCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		require.NoError(t, cmd.ExecuteContext(ctx))
		assert.Contains(t, out.String(), "Deleted the saved token for https://argo.example.com:443")

		stored, err := client.LoadToken(client.ServerKey())
		require.NoError(t, err)
		assert.Nil(t, stored)

		out.Reset()
		cmd = NewLogoutCommand()
		cmd.SetOut(&out)
		require.NoError(t, cmd.ExecuteContext(ctx))
		assert.Contains(t, out.String(), "No saved token for https://argo.example.com:443")

		// Verify the config dir had no leftover temp files.
		dir, err := os.UserConfigDir()
		require.NoError(t, err)
		entries, err := os.ReadDir(dir + "/argo")
		require.NoError(t, err)
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		assert.ElementsMatch(t, []string{"tokens.json", "tokens.json.lock"}, names)
	})
}

func TestSSOUser(t *testing.T) {
	t.Run("server-only Argo Server", func(t *testing.T) {
		_, err := ssoUser(&infopkg.GetUserInfoResponse{})
		require.ErrorContains(t, err, "didn't accept the token as an SSO login")
	})
	t.Run("client mode token", func(t *testing.T) {
		_, err := ssoUser(&infopkg.GetUserInfoResponse{Issuer: "https://kubernetes.default.svc", Subject: "system:serviceaccount:argo:default"})
		require.ErrorContains(t, err, "didn't accept the token as an SSO login")
	})
	t.Run("SSO token", func(t *testing.T) {
		user, err := ssoUser(&infopkg.GetUserInfoResponse{Issuer: clilogin.TokenIssuer, Subject: "alice", Email: "alice@example.com"})
		require.NoError(t, err)
		assert.Equal(t, "alice@example.com", user)
	})
	t.Run("SSO token without names", func(t *testing.T) {
		user, err := ssoUser(&infopkg.GetUserInfoResponse{Issuer: clilogin.TokenIssuer})
		require.NoError(t, err)
		assert.Equal(t, "unknown user", user)
	})
}
