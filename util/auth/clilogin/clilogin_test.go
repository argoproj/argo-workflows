package clilogin

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"maps"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const loopback = "http://127.0.0.1:8085/callback"

// secretToken is long and distinctive, so it can't appear in the ciphertext by chance.
const secretToken = "Bearer v2:plaintext-token-that-must-never-appear-in-the-url"

func newRequest(t *testing.T, s *Session, redirect string) *Request {
	t.Helper()
	params, err := s.Params(redirect)
	require.NoError(t, err)
	r, err := ParseRequest(params)
	require.NoError(t, err)
	require.NotNil(t, r)
	return r
}

func TestRoundTrip(t *testing.T) {
	s, err := NewSession()
	require.NoError(t, err)
	r := newRequest(t, s, loopback)
	assert.Equal(t, "127.0.0.1:8085", r.CallbackHost())

	encoded, err := r.EncodeCookie()
	require.NoError(t, err)
	assert.Less(t, len(encoded), 1024, "the request must fit comfortably in a cookie")
	decoded, isCLI, err := DecodeCookie(encoded)
	require.NoError(t, err)
	assert.True(t, isCLI)
	assert.Equal(t, r, decoded)

	expiry := time.Now().Add(time.Hour).Truncate(time.Second).UTC()
	location, err := decoded.Seal(Payload{Token: secretToken, Expiry: expiry})
	require.NoError(t, err)
	u, err := url.Parse(location)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:8085", u.Host)
	assert.Equal(t, "/callback", u.Path)
	assert.NotContains(t, location, secretToken, "the token must not be in plaintext")
	assert.NotContains(t, location, url.QueryEscape(secretToken), "the token must not be in plaintext")

	p, err := s.Open(u.Query())
	require.NoError(t, err)
	assert.Equal(t, secretToken, p.Token)
	assert.True(t, expiry.Equal(p.Expiry))
}

func TestOpenRejectsWrongStateOrKey(t *testing.T) {
	s, err := NewSession()
	require.NoError(t, err)
	location, err := newRequest(t, s, loopback).Seal(Payload{Token: "t"})
	require.NoError(t, err)
	u, err := url.Parse(location)
	require.NoError(t, err)

	q := u.Query()
	q.Set(ResponseParamState, "wrong")
	_, err = s.Open(q)
	require.ErrorContains(t, err, "state")

	other, err := NewSession()
	require.NoError(t, err)
	q = u.Query()
	q.Set(ResponseParamState, other.state)
	_, err = other.Open(q)
	require.ErrorContains(t, err, "decrypt")
}

func TestOpenRejectsDisallowedAlgorithms(t *testing.T) {
	s, err := NewSession()
	require.NoError(t, err)
	plaintext, err := json.Marshal(Payload{Token: secretToken})
	require.NoError(t, err)

	symKey := make([]byte, 32)
	_, err = rand.Read(symKey)
	require.NoError(t, err)

	cases := map[string]struct {
		alg jose.KeyAlgorithm
		enc jose.ContentEncryption
		key any
	}{
		"wrong key algorithm (ECDH-ES without KW)": {jose.ECDH_ES, jose.A256GCM, &s.key.PublicKey},
		"wrong content encryption (A128GCM)":       {jose.ECDH_ES_A256KW, jose.A128GCM, &s.key.PublicKey},
		"symmetric DIRECT":                         {jose.DIRECT, jose.A256GCM, symKey},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			encrypter, encErr := jose.NewEncrypter(tc.enc, jose.Recipient{Algorithm: tc.alg, Key: tc.key}, nil)
			require.NoError(t, encErr)
			obj, encErr := encrypter.Encrypt(plaintext)
			require.NoError(t, encErr)
			compact, encErr := obj.CompactSerialize()
			require.NoError(t, encErr)

			_, openErr := s.Open(url.Values{
				ResponseParamState: {s.state},
				responseParamToken: {compact},
			})
			require.ErrorContains(t, openErr, "failed to parse token")
		})
	}
}

func TestParseRequestNotCLI(t *testing.T) {
	r, err := ParseRequest(url.Values{"redirect": {"/workflows"}})
	require.NoError(t, err)
	assert.Nil(t, r)
}

func TestParseRequestRejects(t *testing.T) {
	s, err := NewSession()
	require.NoError(t, err)
	valid, err := s.Params(loopback)
	require.NoError(t, err)

	jwk := func(key any) string {
		b, marshalErr := jose.JSONWebKey{Key: key}.MarshalJSON()
		require.NoError(t, marshalErr)
		return string(b)
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	tests := map[string]struct {
		param, value, want string
	}{
		"missing redirect":      {ParamRedirect, "", "required"},
		"https redirect":        {ParamRedirect, "https://127.0.0.1:8085/callback", "plain http"},
		"remote host":           {ParamRedirect, "http://evil.example.com:8085/callback", "loopback"},
		"localhost name":        {ParamRedirect, "http://localhost:8085/callback", "loopback"},
		"no port":               {ParamRedirect, "http://127.0.0.1/callback", "port"},
		"user info":             {ParamRedirect, "http://evil@127.0.0.1:8085/callback", "plain http"},
		"fragment":              {ParamRedirect, "http://127.0.0.1:8085/callback#x", "plain http"},
		"no path":               {ParamRedirect, "http://127.0.0.1:8085", "path"},
		"root path":             {ParamRedirect, "http://127.0.0.1:8085/", "path"},
		"other path":            {ParamRedirect, "http://127.0.0.1:8085/other", "path"},
		"path below callback":   {ParamRedirect, "http://127.0.0.1:8085/callback/x", "path"},
		"encoded path":          {ParamRedirect, "http://127.0.0.1:8085/%63allback", "path"},
		"kubectl proxy path":    {ParamRedirect, "http://127.0.0.1:8001/api/v1/namespaces/default/services/evil/proxy/callback", "path"},
		"query":                 {ParamRedirect, "http://127.0.0.1:8085/callback?x=1", "path"},
		"empty query":           {ParamRedirect, "http://127.0.0.1:8085/callback?", "path"},
		"short state":           {ParamState, "abc", "shorter"},
		"long state":            {ParamState, strings.Repeat("a", maxParamLength+1), "longer"},
		"control char in state": {ParamState, strings.Repeat("\x01", minStateLength), "invalid characters"},
		"html char in state":    {ParamState, strings.Repeat("<", minStateLength), "invalid characters"},
		"control char in key":   {ParamKey, "{\n\"kty\":\"EC\"}", "invalid characters"},
		"not a key":             {ParamKey, "{}", ParamKey},
		"P-384 key":             {ParamKey, jwk(&p384.PublicKey), "P-256"},
		"RSA key":               {ParamKey, jwk(&rsaKey.PublicKey), "P-256"},
		"private key supplied":  {ParamKey, jwk(s.key), "P-256"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			q := url.Values{}
			maps.Copy(q, valid)
			q.Set(tt.param, tt.value)
			_, err := ParseRequest(q)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestValidateRedirectURLIPv6(t *testing.T) {
	require.NoError(t, validateRedirectURL("http://[::1]:8085/callback"))
}

func TestCookieEncodingAndWorstCaseSize(t *testing.T) {
	s, err := NewSession()
	require.NoError(t, err)
	params, err := s.Params(loopback)
	require.NoError(t, err)
	req, err := ParseRequest(params)
	require.NoError(t, err)

	// Craft the worst case for all three fields to verify EncodeCookie fits under
	// 4096 bytes: the longest state and a space-padded JWK key. The redirect has a
	// fixed path and no query, so its worst case is the longest loopback address.
	req.State = strings.Repeat("a", maxParamLength)
	req.RedirectURL = "http://[0000:0000:0000:0000:0000:ffff:127.255.255.255]:65535" + CallbackPath
	req.Key += strings.Repeat(" ", maxParamLength-len(req.Key))
	require.NoError(t, req.Validate())
	cookieVal, err := req.EncodeCookie()
	require.NoError(t, err)
	assert.True(t, IsCookieValue(cookieVal))
	assert.Less(t, len(cookieVal), 4096)

	decoded, isCLI, err := DecodeCookie(cookieVal)
	require.NoError(t, err)
	assert.True(t, isCLI)
	assert.Equal(t, req, decoded)

	_, isCLI, err = DecodeCookie("/workflows")
	require.NoError(t, err)
	assert.False(t, isCLI)
	assert.False(t, IsCookieValue("/workflows"))
}
