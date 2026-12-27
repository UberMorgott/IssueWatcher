package github

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/UberMorgott/issuewatcher/internal/provider"
	"github.com/UberMorgott/issuewatcher/internal/provider/github/githubtest"
)

func newAuth(t *testing.T, gh *githubtest.Server) *Auth {
	t.Helper()
	a := NewAuth(filepath.Join(t.TempDir(), "secrets"))
	a.WebURL, a.APIURL, a.HTTP = gh.URL, gh.URL, gh.Client()
	a.PollUnit = time.Millisecond
	return a
}

// signIn runs manifest conversion + web flow against the fake.
func signIn(t *testing.T, gh *githubtest.Server, a *Auth) Token {
	t.Helper()
	if _, err := a.ConvertManifest(t.Context(), githubtest.ManifestCode, 4567); err != nil {
		t.Fatal(err)
	}
	verifier, challenge := PKCE()
	tok, err := a.Exchange(t.Context(), gh.IssueCode(challenge), verifier, "http://127.0.0.1:4567"+CallbackPath)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestManifestShape(t *testing.T) {
	body, err := Manifest("IssueWatcher-abc", 4567)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	perms, _ := m["default_permissions"].(map[string]any)
	want := map[string]string{"issues": "write", "pull_requests": "write", "contents": "write", "metadata": "read"}
	for k, v := range want {
		if perms[k] != v {
			t.Errorf("permission %s = %v, want %s", k, perms[k], v)
		}
	}
	if m["public"] != false || m["redirect_url"] != "http://127.0.0.1:4567"+AppCreatedPath {
		t.Errorf("public/redirect_url: %v %v", m["public"], m["redirect_url"])
	}
	cb, _ := m["callback_urls"].([]any)
	if len(cb) != 2 || cb[0] != "http://127.0.0.1:4567"+CallbackPath || cb[1] != "http://127.0.0.1"+CallbackPath {
		t.Errorf("callback_urls = %v", cb)
	}
	hook, _ := m["hook_attributes"].(map[string]any)
	if hook["active"] != false {
		t.Errorf("webhook must be inactive: %v", hook)
	}
	if n := AppName(); !strings.HasPrefix(n, "IssueWatcher-") || len(n) > 34 {
		t.Errorf("app name %q", n)
	}
}

func TestConvertManifestStoresCredentials(t *testing.T) {
	gh := githubtest.New(t)
	a := newAuth(t, gh)
	if _, err := a.App(); !errors.Is(err, ErrNoApp) {
		t.Fatalf("before conversion: %v", err)
	}
	if _, err := a.ConvertManifest(t.Context(), "wrong-code", 1); err == nil {
		t.Fatal("bad code accepted")
	}
	app, err := a.ConvertManifest(t.Context(), githubtest.ManifestCode, 4567)
	if err != nil {
		t.Fatal(err)
	}
	got, err := a.App()
	if err != nil || got.ClientID != githubtest.ClientID || got.ClientSecret != githubtest.ClientSecret ||
		got.PEM == "" || got.Slug != "issuewatcher-test" || got.RegisteredPort != 4567 || got.Owner != githubtest.Login {
		t.Fatalf("stored app %+v err %v", got, err)
	}
	if u := a.InstallURL(app); u != gh.URL+"/apps/issuewatcher-test/installations/new" {
		t.Errorf("install url %s", u)
	}
}

func TestAuthorizeURLCarriesPKCEAndState(t *testing.T) {
	a := NewAuth(t.TempDir())
	verifier, challenge := PKCE()
	if len(verifier) != 43 || len(challenge) != 43 {
		t.Fatalf("verifier/challenge length %d/%d, want 43", len(verifier), len(challenge))
	}
	u, err := url.Parse(a.AuthorizeURL(App{ClientID: "cid"}, "http://127.0.0.1:9/cb", "st", challenge))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Host != "github.com" || u.Path != "/login/oauth/authorize" || q.Get("client_id") != "cid" ||
		q.Get("state") != "st" || q.Get("code_challenge") != challenge || q.Get("code_challenge_method") != "S256" ||
		q.Get("redirect_uri") != "http://127.0.0.1:9/cb" {
		t.Fatalf("authorize url %s", u)
	}
}

func TestExchangeRequiresMatchingVerifier(t *testing.T) {
	gh := githubtest.New(t)
	a := newAuth(t, gh)
	if _, err := a.ConvertManifest(t.Context(), githubtest.ManifestCode, 1); err != nil {
		t.Fatal(err)
	}
	_, challenge := PKCE()
	other, _ := PKCE()
	_, err := a.Exchange(t.Context(), gh.IssueCode(challenge), other, "r")
	var oe *OAuthError
	if !errors.As(err, &oe) || oe.Code != "invalid_grant" {
		t.Fatalf("wrong verifier: err %v", err)
	}
}

func TestExchangeStoresTokenAndLogin(t *testing.T) {
	gh := githubtest.New(t)
	a := newAuth(t, gh)
	tok := signIn(t, gh, a)
	if tok.Login != githubtest.Login || tok.RefreshToken == "" || tok.Expiry.IsZero() {
		t.Fatalf("token %+v", tok)
	}
	// A fresh Auth over the same dir reads it back from disk.
	b := newAuth(t, gh)
	b.Dir = a.Dir
	if b.Login() != githubtest.Login {
		t.Fatalf("login after reload = %q", b.Login())
	}
	raw, err := os.ReadFile(filepath.Join(a.Dir, tokenFile))
	if err != nil || !strings.Contains(string(raw), tok.AccessToken) {
		t.Fatalf("token file: %v", err)
	}
}

func TestAccessTokenRefreshesNearExpiry(t *testing.T) {
	gh := githubtest.New(t)
	a := newAuth(t, gh)
	tok := signIn(t, gh, a)

	got, err := a.AccessToken(t.Context())
	if r, _ := gh.Counts(); err != nil || got != tok.AccessToken || r != 0 {
		t.Fatalf("fresh token: %q err %v refreshes %d", got, err, r)
	}
	a.Now = func() time.Time { return time.Now().Add(8 * time.Hour) } // past expiry
	got, err = a.AccessToken(t.Context())
	if r, _ := gh.Counts(); err != nil || got == tok.AccessToken || r != 1 {
		t.Fatalf("refreshed token: %q err %v refreshes %d", got, err, r)
	}
	if a.Login() != githubtest.Login {
		t.Fatal("login lost on refresh")
	}
}

func TestDeadRefreshTokenSignsOut(t *testing.T) {
	gh := githubtest.New(t)
	a := newAuth(t, gh)
	signIn(t, gh, a)
	a.mu.Lock()
	a.token.RefreshToken = "refresh-unknown"
	a.token.Expiry = time.Now().Add(-time.Minute)
	a.mu.Unlock()
	if _, err := a.AccessToken(t.Context()); !errors.Is(err, provider.ErrNotSignedIn) {
		t.Fatalf("dead refresh: err %v", err)
	}
	if a.Login() != "" {
		t.Fatal("token kept after failed refresh")
	}
}

func TestNonExpiringTokenIsUsedAsIs(t *testing.T) {
	gh := githubtest.New(t)
	gh.Mu.Lock()
	gh.ExpiresIn = 0
	gh.Mu.Unlock()
	a := newAuth(t, gh)
	tok := signIn(t, gh, a)
	a.Now = func() time.Time { return time.Now().Add(1000 * time.Hour) }
	if got, err := a.AccessToken(t.Context()); err != nil || got != tok.AccessToken {
		t.Fatalf("non-expiring: %q %v", got, err)
	}
}

func TestDeviceFlow(t *testing.T) {
	gh := githubtest.New(t)
	a := newAuth(t, gh)
	if _, err := a.ConvertManifest(t.Context(), githubtest.ManifestCode, 1); err != nil {
		t.Fatal(err)
	}
	dc, err := a.DeviceStart(t.Context())
	if err != nil || dc.UserCode != "ABCD-1234" {
		t.Fatalf("device start %+v %v", dc, err)
	}
	tok, err := a.DevicePoll(t.Context(), dc)
	if _, hits := gh.Counts(); err != nil || tok.Login != githubtest.Login || hits != 2 {
		t.Fatalf("device poll %+v err %v hits %d", tok, err, hits)
	}
}

// holdToken delays token endpoint calls: started gets a value when one
// arrives, which waits for release before reaching the fake.
type holdToken struct {
	next             http.RoundTripper
	started, release chan struct{}
}

func (h holdToken) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/login/oauth/access_token" {
		h.started <- struct{}{}
		<-h.release
	}
	return h.next.RoundTrip(r)
}

// A refresh that completes after Logout must not sign the user back in.
func TestLogoutDropsLateRefresh(t *testing.T) {
	gh := githubtest.New(t)
	a := newAuth(t, gh)
	signIn(t, gh, a)
	h := holdToken{next: gh.Client().Transport, started: make(chan struct{}, 1), release: make(chan struct{})}
	a.HTTP = &http.Client{Transport: h}
	a.Now = func() time.Time { return time.Now().Add(8 * time.Hour) } // past expiry: AccessToken refreshes
	done := make(chan error, 1)
	go func() { _, err := a.AccessToken(t.Context()); done <- err }()
	<-h.started
	if err := a.Logout(); err != nil {
		t.Fatal(err)
	}
	close(h.release)
	if err := <-done; !errors.Is(err, provider.ErrNotSignedIn) {
		t.Fatalf("late refresh: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.Dir, tokenFile)); !os.IsNotExist(err) {
		t.Fatalf("token file after logout: %v", err)
	}
	if a.Login() != "" {
		t.Fatal("signed back in by a late refresh")
	}
}

type holdRefreshAndSwitchUser struct {
	next          http.RoundTripper
	started       chan struct{}
	release       chan struct{}
	overrideLogin *atomic.Bool
}

func (h holdRefreshAndSwitchUser) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/login/oauth/access_token" && r.Body != nil {
		raw, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		if strings.Contains(string(raw), "grant_type=refresh_token") {
			h.started <- struct{}{}
			<-h.release
		}
	}
	if r.URL.Path == "/user" && h.overrideLogin.Load() {
		body := `{"login":"account-b","avatar_url":"https://example.invalid/b.png"}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": {"application/json"}},
		}, nil
	}
	return h.next.RoundTrip(r)
}

// Account B completing a new login while account A's refresh is in flight must
// bump gen so account A's late refresh cannot overwrite account B's token.
func TestNewLoginDropsInFlightRefreshFromPreviousAccount(t *testing.T) {
	gh := githubtest.New(t)
	a := newAuth(t, gh)
	tokA := signIn(t, gh, a)

	var overrideLogin atomic.Bool
	h := holdRefreshAndSwitchUser{
		next:          gh.Client().Transport,
		started:       make(chan struct{}, 1),
		release:       make(chan struct{}),
		overrideLogin: &overrideLogin,
	}
	a.HTTP = &http.Client{Transport: h}
	a.Now = func() time.Time { return time.Now().Add(8 * time.Hour) }

	refreshDone := make(chan error, 1)
	go func() {
		_, err := a.AccessToken(t.Context())
		refreshDone <- err
	}()
	<-h.started

	overrideLogin.Store(true)
	verifierB, challengeB := PKCE()
	tokB, err := a.Exchange(t.Context(), gh.IssueCode(challengeB), verifierB, "http://127.0.0.1:4567"+CallbackPath)
	if err != nil {
		t.Fatalf("account B exchange: %v", err)
	}
	if tokB.Login != "account-b" || tokB.AccessToken == tokA.AccessToken {
		t.Fatalf("account B token = %+v (A was %+v)", tokB, tokA)
	}

	close(h.release)
	if err := <-refreshDone; !errors.Is(err, provider.ErrNotSignedIn) {
		t.Fatalf("in-flight account A refresh err = %v, want ErrNotSignedIn", err)
	}
	if a.Login() != "account-b" {
		t.Fatalf("login after late refresh = %q, want account-b", a.Login())
	}
	got, err := a.AccessToken(t.Context())
	if err != nil || got != tokB.AccessToken {
		t.Fatalf("active token = %q err %v, want account B %q", got, err, tokB.AccessToken)
	}

	reloaded := newAuth(t, gh)
	reloaded.Dir = a.Dir
	reloaded.Now = a.Now
	if reloaded.Login() != "account-b" {
		t.Fatalf("reloaded login = %q, want account-b", reloaded.Login())
	}
	if diskTok, err := reloaded.AccessToken(t.Context()); err != nil || diskTok != tokB.AccessToken {
		t.Fatalf("reloaded token = %q err %v, want %q", diskTok, err, tokB.AccessToken)
	}
}

func TestLogoutKeepsApp(t *testing.T) {
	gh := githubtest.New(t)
	a := newAuth(t, gh)
	signIn(t, gh, a)
	if err := a.Logout(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AccessToken(t.Context()); !errors.Is(err, provider.ErrNotSignedIn) {
		t.Fatalf("after logout: %v", err)
	}
	if _, err := a.App(); err != nil {
		t.Fatalf("app lost on logout: %v", err)
	}
}

func TestIsPermanentRefreshError(t *testing.T) {
	for _, code := range []string{
		"bad_refresh_token", "invalid_grant", "incorrect_client_credentials",
		"unauthorized_client", "access_denied",
	} {
		if !isPermanentRefreshError(&OAuthError{Code: code}) {
			t.Errorf("oauth code %q: want permanent", code)
		}
	}
	for _, code := range []string{"temporarily_unavailable", "server_error", "slow_down", "unknown_transient"} {
		if isPermanentRefreshError(&OAuthError{Code: code}) {
			t.Errorf("oauth code %q: must NOT be permanent", code)
		}
	}
	if !isPermanentRefreshError(&statusError{code: http.StatusBadRequest, msg: "bad_refresh_token"}) {
		t.Error("non-transient 400: want permanent")
	}
	if !isPermanentRefreshError(&statusError{code: http.StatusUnauthorized, msg: "unauthorized"}) {
		t.Error("non-transient 401: want permanent")
	}
	if isPermanentRefreshError(&statusError{code: http.StatusBadRequest, msg: `{"error":"temporarily_unavailable"}`}) {
		t.Error("transient 400 temporarily_unavailable: must NOT be permanent")
	}
	if isPermanentRefreshError(&statusError{code: http.StatusServiceUnavailable, msg: "503"}) {
		t.Error("503: must NOT be permanent")
	}
}

type oauthErrorOnce struct {
	next   http.RoundTripper
	code   string
	failed bool
}

func (o *oauthErrorOnce) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/login/oauth/access_token" && !o.failed {
		o.failed = true
		body := `{"error":"` + o.code + `","error_description":"try again"}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       &stringReadCloser{strings.NewReader(body)},
			Header:     http.Header{"Content-Type": {"application/json"}},
		}, nil
	}
	return o.next.RoundTrip(r)
}

type stringReadCloser struct{ *strings.Reader }

func (stringReadCloser) Close() error { return nil }

func TestTransientOAuthRefreshErrorKeepsToken(t *testing.T) {
	for _, code := range []string{"temporarily_unavailable", "server_error"} {
		t.Run(code, func(t *testing.T) {
			gh := githubtest.New(t)
			a := newAuth(t, gh)
			signIn(t, gh, a)
			a.HTTP = &http.Client{Transport: &oauthErrorOnce{next: gh.Client().Transport, code: code}}
			a.Now = func() time.Time { return time.Now().Add(8 * time.Hour) }

			_, err := a.AccessToken(t.Context())
			var oe *OAuthError
			if !errors.As(err, &oe) || oe.Code != code {
				t.Fatalf("err = %v, want OAuthError(%s)", err, code)
			}
			if errors.Is(err, provider.ErrNotSignedIn) || errors.Is(err, provider.ErrRelogin) {
				t.Fatalf("transient oauth error %s triggered sign-out: %v", code, err)
			}
			if a.Login() != githubtest.Login {
				t.Fatalf("transient oauth error %s wiped login", code)
			}
			// Subsequent refresh succeeds with the preserved refresh token.
			if got, err := a.AccessToken(t.Context()); err != nil || got == "" {
				t.Fatalf("recovery after %s: %q %v", code, got, err)
			}
		})
	}
}
