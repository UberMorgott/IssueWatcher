package signin

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/UberMorgott/issuewatcher/internal/browser"
	"github.com/UberMorgott/issuewatcher/internal/provider"
	"github.com/UberMorgott/issuewatcher/internal/websession"
)

type fakeBrowser struct {
	mu      sync.Mutex
	cookies []browser.Cookie
	window  bool
	opened  int
	stops   int
	cleared int
	hold    chan struct{} // non-nil: Cookies waits for it to close
	reads   int
}

func (f *fakeBrowser) Cookies(context.Context, []string) ([]browser.Cookie, error) {
	f.mu.Lock()
	f.reads++
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		<-hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]browser.Cookie(nil), f.cookies...), nil
}

func (f *fakeBrowser) count(p *int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *p
}

func (f *fakeBrowser) OpenWindow(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.window = true
	f.opened++
	return nil
}

func (f *fakeBrowser) WindowOpen(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.window
}

func (f *fakeBrowser) ClearSite(context.Context, []string, []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cookies = nil
	f.cleared++
	return nil
}

func (f *fakeBrowser) UserAgent() string { return "UA" }
func (f *fakeBrowser) Name() string      { return "Fake" }
func (f *fakeBrowser) Stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.window = false
	f.stops++
}

func (f *fakeBrowser) signIn(v string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cookies = []browser.Cookie{{Name: "sid", Value: v, Domain: ".example.com", Path: "/", Session: true}}
}

// probe: "good" and "fresh" are signed in, anything else is not.
func probe(_ context.Context, jar *websession.Jar) (string, error) {
	switch jar.Value("sid") {
	case "good", "fresh":
		return "Morgott", nil
	}
	return "", fmt.Errorf("%w: test", provider.ErrNotSignedIn)
}

func newManager(t *testing.T) (*Manager, *fakeBrowser) {
	jar, err := websession.Open(filepath.Join(t.TempDir(), "p.json"))
	if err != nil {
		t.Fatal(err)
	}
	fb := &fakeBrowser{}
	m := New(Spec{Platform: "p", LoginURL: "https://www.example.com/login", Domains: []string{"example.com"},
		Probe: probe, Interval: 5 * time.Millisecond, Timeout: time.Second}, jar, fb)
	return m, fb
}

func waitDone(t *testing.T, m *Manager) provider.Login {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if l := m.Status(); !l.InProgress {
			return l
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("sign-in still waiting")
	return provider.Login{}
}

func TestStoredSessionIsSilent(t *testing.T) {
	m, fb := newManager(t)
	_ = m.Jar().Replace([]websession.Cookie{{Name: "sid", Value: "good", Domain: ".example.com", Path: "/"}}, "UA", "", SourceWindow)
	l, err := m.Login(context.Background())
	if err != nil || !l.LoggedIn || l.Account != "Morgott" || l.Source != SourceWindow || fb.opened != 0 {
		t.Fatalf("login = %+v, %v, opened %d", l, err, fb.opened)
	}
}

// The live Nexus jar: the session cookie expired, Cloudflare / tracking
// cookies outlive it → not signed in, and «Подключить» goes on to the window.
func TestExpiredSessionCookieIsSignedOut(t *testing.T) {
	jar, err := websession.Open(filepath.Join(t.TempDir(), "p.json"))
	if err != nil {
		t.Fatal(err)
	}
	fb := &fakeBrowser{}
	m := New(Spec{Platform: "p", LoginURL: "https://www.example.com/login", Domains: []string{"example.com"}, SessionCookie: "sid",
		Probe: probe, Interval: 5 * time.Millisecond, Timeout: time.Second}, jar, fb)
	past, future := time.Now().Add(-time.Hour), time.Now().Add(365*24*time.Hour)
	_ = jar.Replace([]websession.Cookie{
		{Name: "sid", Value: "good", Domain: ".example.com", Path: "/", Expires: past},
		{Name: "cf_clearance", Value: "x", Domain: ".example.com", Path: "/", Expires: future},
	}, "UA", "Morgott", SourceWindow)
	if jar.Empty() || m.SignedIn() || m.Status().LoggedIn {
		t.Fatalf("empty=%v signedIn=%v status=%+v: an expired session cookie must read as signed out", jar.Empty(), m.SignedIn(), m.Status())
	}
	if l, err := m.Login(context.Background()); err != nil || !l.Window || fb.opened != 1 {
		t.Fatalf("login = %+v, %v, opened %d: want the sign-in window", l, err, fb.opened)
	}
	m.Cancel()
	_ = jar.Replace([]websession.Cookie{{Name: "sid", Value: "good", Domain: ".example.com", Path: "/", Expires: future}}, "UA", "Morgott", SourceWindow)
	if !m.SignedIn() || !m.Status().LoggedIn {
		t.Fatal("a live session cookie must read as signed in")
	}
}

func TestProfileCapture(t *testing.T) {
	m, fb := newManager(t)
	_ = m.Jar().Replace([]websession.Cookie{{Name: "sid", Value: "expired", Domain: ".example.com", Path: "/"}}, "UA", "", SourceWindow)
	fb.signIn("good")
	l, err := m.Login(context.Background())
	if err != nil || !l.LoggedIn || l.Source != SourceProfile || fb.opened != 0 {
		t.Fatalf("login = %+v, %v", l, err)
	}
	if m.Jar().Value("sid") != "good" || m.Jar().Account() != "Morgott" {
		t.Fatal("profile session not stored")
	}
}

func TestRestoreRejectsStaleSessionWithoutOpeningWindow(t *testing.T) {
	m, fb := newManager(t)
	if err := m.Jar().Replace([]websession.Cookie{{Name: "sid", Value: "expired", Domain: ".example.com", Path: "/"}}, "UA", "Morgott", SourceWindow); err != nil {
		t.Fatal(err)
	}
	if err := m.Restore(t.Context()); err != nil || m.Status().LoggedIn || m.SignedIn() || fb.opened != 0 {
		t.Fatalf("rejected session: %+v, opened %d, err %v", m.Status(), fb.opened, err)
	}
	fb.signIn("fresh")
	if err := m.Restore(t.Context()); err != nil || !m.Status().LoggedIn || fb.opened != 0 {
		t.Fatalf("restored session: %+v, opened %d, err %v", m.Status(), fb.opened, err)
	}
	if err := m.Logout(t.Context()); err != nil {
		t.Fatal(err)
	}
	fb.signIn("fresh")
	if err := m.Restore(t.Context()); err != nil || m.Status().LoggedIn || fb.opened != 0 {
		t.Fatalf("restore undid logout: %+v, opened %d, err %v", m.Status(), fb.opened, err)
	}
}

func TestRestoreIgnoresUnrelatedCookies(t *testing.T) {
	m, fb := newManager(t)
	m.spec.SessionCookie = "required"
	fb.signIn("good")
	m.spec.Probe = func(context.Context, *websession.Jar) (string, error) {
		t.Fatal("unrelated cookies triggered an account request")
		return "", nil
	}
	if err := m.Restore(t.Context()); err != nil || fb.opened != 0 {
		t.Fatalf("restore opened %d windows, err %v", fb.opened, err)
	}
}

func TestWindowCapture(t *testing.T) {
	m, fb := newManager(t)
	l, err := m.Login(context.Background())
	if err != nil || !l.InProgress || !l.Window || fb.opened != 1 {
		t.Fatalf("login = %+v, %v", l, err)
	}
	if again, _ := m.Login(context.Background()); !again.InProgress || fb.opened != 1 {
		t.Fatal("a second «Подключить» opened another window")
	}
	time.Sleep(20 * time.Millisecond)
	fb.signIn("fresh")
	l = waitDone(t, m)
	if !l.LoggedIn || l.Account != "Morgott" || l.Source != SourceWindow || fb.WindowOpen(context.Background()) {
		t.Fatalf("after sign-in: %+v (window must close)", l)
	}
}

func TestWindowClosedByUser(t *testing.T) {
	m, fb := newManager(t)
	if _, err := m.Login(context.Background()); err != nil {
		t.Fatal(err)
	}
	fb.Stop() // the user closes the window
	if l := waitDone(t, m); l.LoggedIn || l.Detail != "окно входа закрыто" {
		t.Fatalf("status = %+v", l)
	}
}

func TestCancel(t *testing.T) {
	m, _ := newManager(t)
	if _, err := m.Login(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.Cancel()
	if l := m.Status(); l.InProgress || l.LoggedIn || l.Detail != "вход отменён" {
		t.Fatalf("status = %+v", l)
	}
}

func TestLogoutThenNoSilentCapture(t *testing.T) {
	m, fb := newManager(t)
	fb.signIn("good")
	if l, _ := m.Login(context.Background()); !l.LoggedIn {
		t.Fatal("not signed in")
	}
	if err := m.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !m.Jar().Empty() || fb.cleared != 1 {
		t.Fatal("logout kept the session")
	}
	l, err := m.Login(context.Background())
	if err != nil || l.LoggedIn || !l.InProgress {
		t.Fatalf("login after logout = %+v, %v (must open the window, not capture silently)", l, err)
	}
	m.Cancel()
}

// F2: «Выйти» while the profile probe of a «Подключить» is in flight: the
// probe's late success must not write the cleared session back.
func TestLogoutDuringProfileProbeStoresNothing(t *testing.T) {
	jar, err := websession.Open(filepath.Join(t.TempDir(), "p.json"))
	if err != nil {
		t.Fatal(err)
	}
	fb := &fakeBrowser{}
	fb.signIn("good")
	entered, release := make(chan struct{}), make(chan struct{})
	slow := func(ctx context.Context, j *websession.Jar) (string, error) {
		close(entered)
		<-release // a probe that answers after «Выйти» (its HTTP call was already on the wire)
		return probe(ctx, j)
	}
	m := New(Spec{Platform: "p", LoginURL: "https://www.example.com/login", Domains: []string{"example.com"},
		Probe: slow, Interval: 5 * time.Millisecond, Timeout: time.Second}, jar, fb)
	type res struct {
		l   provider.Login
		err error
	}
	got := make(chan res, 1)
	go func() { l, err := m.Login(context.Background()); got <- res{l, err} }()
	<-entered
	out := make(chan error, 1)
	go func() { out <- m.Logout(context.Background()) }()
	time.Sleep(30 * time.Millisecond) // Logout has cancelled the attempt
	close(release)
	if err := <-out; err != nil {
		t.Fatal(err)
	}
	r := <-got
	if r.err != nil || r.l.LoggedIn {
		t.Fatalf("stale login = %+v, %v", r.l, r.err)
	}
	if !m.Jar().Empty() {
		t.Fatal("the stale probe wrote the session back after «Выйти»")
	}
	if fb.count(&fb.opened) != 0 {
		t.Fatal("a cancelled attempt opened the window")
	}
}

// F2: two «Подключить» at once run one attempt: one window, not two.
func TestParallelLoginsOneAttempt(t *testing.T) {
	m, fb := newManager(t)
	hold := make(chan struct{})
	fb.mu.Lock()
	fb.hold = hold
	fb.mu.Unlock()
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if l, err := m.Login(context.Background()); err != nil || !l.InProgress {
				t.Errorf("login = %+v, %v", l, err)
			}
		})
	}
	time.Sleep(30 * time.Millisecond)
	close(hold)
	wg.Wait()
	if n := fb.count(&fb.opened); n != 1 {
		t.Fatalf("windows opened = %d, want 1", n)
	}
	if n := fb.count(&fb.reads); n != 1 {
		t.Fatalf("profile reads = %d, want 1 (the second «Подключить» joins the first)", n)
	}
	m.Cancel()
}

// F5: two platforms share one browser: «Подключить» of the second while the
// first's window is open neither stops that window nor opens another.
func TestSharedBrowserOneWindow(t *testing.T) {
	fb := &fakeBrowser{}
	mk := func(name string) *Manager {
		jar, err := websession.Open(filepath.Join(t.TempDir(), name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		return New(Spec{Platform: name, LoginURL: "https://www.example.com/login", Domains: []string{"example.com"},
			Probe: probe, Interval: 5 * time.Millisecond, Timeout: time.Second}, jar, fb)
	}
	a, b := mk("alpha"), mk("beta")
	if l, err := a.Login(context.Background()); err != nil || !l.InProgress {
		t.Fatalf("alpha: %+v, %v", l, err)
	}
	stops := fb.count(&fb.stops)
	l, err := b.Login(context.Background())
	if err != nil || l.InProgress || l.LoggedIn || l.Detail == "" {
		t.Fatalf("beta while alpha's window is open: %+v, %v", l, err)
	}
	if fb.count(&fb.stops) != stops || fb.count(&fb.opened) != 1 || !a.Status().InProgress {
		t.Fatal("beta's «Подключить» stopped alpha's window or opened another")
	}
	b.Cancel() // beta has nothing waiting: alpha's window stays
	if !fb.WindowOpen(context.Background()) {
		t.Fatal("beta's cancel closed alpha's window")
	}
	a.Cancel()
	if l, err := b.Login(context.Background()); err != nil || !l.InProgress || fb.count(&fb.opened) != 2 {
		t.Fatalf("beta after alpha ended: %+v, %v", l, err)
	}
	b.Cancel()
}

// A 401/419 from one endpoint (e.g. Nexus www /api/flamework) marks the session
// rejected immediately and prevents Restore or Login from silently re-capturing
// the exact same cookie even if Probe (api-router) still accepts it.
func TestRejectBlocksReCaptureUntilNewSession(t *testing.T) {
	m, fb := newManager(t)
	m.spec.SessionCookie = "sid"
	fb.signIn("good")
	if l, err := m.Login(t.Context()); err != nil || !l.LoggedIn {
		t.Fatalf("initial login = %+v, %v", l, err)
	}
	m.Reject()
	if m.SignedIn() || m.Status().LoggedIn {
		t.Fatalf("after Reject: signedIn=%v status=%+v", m.SignedIn(), m.Status())
	}
	if err := m.Restore(t.Context()); err != nil || m.SignedIn() || m.Status().LoggedIn || fb.count(&fb.opened) != 0 {
		t.Fatalf("restore re-accepted rejected cookie: signedIn=%v status=%+v opened=%d err=%v", m.SignedIn(), m.Status(), fb.count(&fb.opened), err)
	}
	l, err := m.Login(t.Context())
	if err != nil || !l.Window || !l.InProgress || fb.count(&fb.opened) != 1 {
		t.Fatalf("login after reject = %+v, %v, opened=%d (want sign-in window)", l, err, fb.count(&fb.opened))
	}
	time.Sleep(25 * time.Millisecond)
	if !m.Status().InProgress {
		t.Fatalf("window auto-closed on the same rejected cookie: %+v", m.Status())
	}
	fb.signIn("fresh")
	if l = waitDone(t, m); !l.LoggedIn || m.Jar().Value("sid") != "fresh" {
		t.Fatalf("fresh session after window sign-in = %+v, sid=%q", l, m.Jar().Value("sid"))
	}
}

type bounceBrowser struct {
	*fakeBrowser
	visitFn func(ctx context.Context, u string) error
	visits  atomic.Int32
}

func (b *bounceBrowser) Visit(ctx context.Context, u string) error {
	b.visits.Add(1)
	if b.visitFn != nil {
		return b.visitFn(ctx, u)
	}
	return nil
}

func TestRestoreTransientErrorDoesNotReject(t *testing.T) {
	jar, err := websession.Open(filepath.Join(t.TempDir(), "p.json"))
	if err != nil {
		t.Fatal(err)
	}
	_ = jar.Replace([]websession.Cookie{{Name: "sid", Value: "good", Domain: ".example.com", Path: "/"}}, "UA", "Morgott", SourceWindow)
	fb := &fakeBrowser{}
	for _, terr := range []error{
		websession.ErrChallenge,
		browser.ErrChallenge,
		context.DeadlineExceeded,
		errors.New("temporary network outage"),
		fmt.Errorf("%w: %w", provider.ErrNotSignedIn, websession.ErrChallenge),
	} {
		m := New(Spec{
			Platform: "p", LoginURL: "https://www.example.com/login", Domains: []string{"example.com"},
			Probe: func(context.Context, *websession.Jar) (string, error) { return "", terr },
		}, jar, fb)
		if err := m.Restore(t.Context()); err == nil {
			t.Fatalf("transient %v: expected error", terr)
		}
		if !m.SignedIn() || !m.Status().LoggedIn {
			t.Fatalf("transient %v poisoned session: signedIn=%v status=%+v", terr, m.SignedIn(), m.Status())
		}
	}
}

func TestRestoreSilentRefreshBounceAndDefinitiveReject(t *testing.T) {
	jar, err := websession.Open(filepath.Join(t.TempDir(), "p.json"))
	if err != nil {
		t.Fatal(err)
	}
	_ = jar.Replace([]websession.Cookie{{Name: "sid", Value: "stale", Domain: ".example.com", Path: "/"}}, "UA", "Morgott", SourceWindow)
	bb := &bounceBrowser{fakeBrowser: &fakeBrowser{}}
	bb.signIn("stale")

	// Transient error during bounce must NOT Reject.
	bb.visitFn = func(context.Context, string) error { return browser.ErrChallenge }
	m := New(Spec{
		Platform: "p", LoginURL: "https://www.example.com/login", SilentRefreshURL: "https://www.example.com/sso",
		Domains: []string{"example.com"}, Probe: probe,
	}, jar, bb)
	if err := m.Restore(t.Context()); !errors.Is(err, browser.ErrChallenge) {
		t.Fatalf("bounce challenge err = %v", err)
	}
	if !m.SignedIn() || bb.visits.Load() != 1 {
		t.Fatalf("transient bounce rejected session: signedIn=%v visits=%d", m.SignedIn(), bb.visits.Load())
	}

	// Successful bounce renews cookies silently.
	bb.visitFn = func(_ context.Context, u string) error {
		if u != "https://www.example.com/sso" {
			t.Errorf("visited %q", u)
		}
		bb.signIn("fresh")
		return nil
	}
	if err := m.Restore(t.Context()); err != nil {
		t.Fatalf("bounce recover err = %v", err)
	}
	if !m.SignedIn() || m.Jar().Value("sid") != "fresh" || bb.count(&bb.opened) != 0 {
		t.Fatalf("after bounce: signedIn=%v sid=%q opened=%d", m.SignedIn(), m.Jar().Value("sid"), bb.count(&bb.opened))
	}

	// Definitive unauthenticated after bounce rejects stored session.
	_ = jar.Replace([]websession.Cookie{{Name: "sid", Value: "dead", Domain: ".example.com", Path: "/"}}, "UA", "Morgott", SourceWindow)
	bb.signIn("dead")
	bb.visitFn = func(context.Context, string) error { return nil }
	if err := m.Restore(t.Context()); err != nil {
		t.Fatalf("definitive unauth err = %v", err)
	}
	if m.SignedIn() || m.Status().LoggedIn {
		t.Fatalf("still signed in after definitive unauth bounce: %+v", m.Status())
	}
}

func TestRestoreSingleflightDeduplicatesConcurrentCalls(t *testing.T) {
	jar, err := websession.Open(filepath.Join(t.TempDir(), "p.json"))
	if err != nil {
		t.Fatal(err)
	}
	_ = jar.Replace([]websession.Cookie{{Name: "sid", Value: "good", Domain: ".example.com", Path: "/"}}, "UA", "Morgott", SourceWindow)
	gate := make(chan struct{})
	started := make(chan struct{}, 2)
	var probes atomic.Int32
	m := New(Spec{
		Platform: "p", LoginURL: "https://www.example.com/login", Domains: []string{"example.com"},
		Probe: func(context.Context, *websession.Jar) (string, error) {
			probes.Add(1)
			started <- struct{}{}
			<-gate
			return "Morgott", nil
		},
	}, jar, &fakeBrowser{})

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Go(func() { errs[i] = m.Restore(t.Context()) })
	}
	<-started
	time.Sleep(25 * time.Millisecond)
	close(gate)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || probes.Load() != 1 {
		t.Fatalf("errs=%v probes=%d (want 1)", errs, probes.Load())
	}
}

func TestSyncFromBrowserGuardrails(t *testing.T) {
	t.Run("session cookie set", func(t *testing.T) {
		m, fb := newManager(t)
		m.spec.SessionCookie = "sid"
		_ = m.Jar().Replace([]websession.Cookie{
			{Name: "sid", Value: "good", Domain: ".example.com", Path: "/"},
			{Name: "cf_clearance", Value: "old", Domain: ".example.com", Path: "/"},
		}, "UA", "Morgott", SourceWindow)

		// Auxiliary cookie rotation with same live session cookie succeeds.
		m.syncFromBrowser([]browser.Cookie{
			{Name: "sid", Value: "good", Domain: ".example.com", Path: "/", Session: true},
			{Name: "cf_clearance", Value: "new", Domain: ".example.com", Path: "/", Session: true},
		}, "UA")
		if m.Jar().Value("cf_clearance") != "new" || m.Jar().Account() != "Morgott" {
			t.Fatalf("auxiliary sync failed: cf=%q account=%q", m.Jar().Value("cf_clearance"), m.Jar().Account())
		}

		// Changed session token must NOT overwrite verified session with old account.
		m.syncFromBrowser([]browser.Cookie{
			{Name: "sid", Value: "other-user", Domain: ".example.com", Path: "/", Session: true},
		}, "UA")
		if m.Jar().Value("sid") != "good" || m.Jar().Account() != "Morgott" {
			t.Fatalf("unverified session change overwrote jar: sid=%q account=%q", m.Jar().Value("sid"), m.Jar().Account())
		}

		// When rejected, syncFromBrowser must NEVER overwrite or clear rejected.
		m.Reject()
		m.syncFromBrowser([]browser.Cookie{
			{Name: "sid", Value: "fresh", Domain: ".example.com", Path: "/", Session: true},
			{Name: "cf_clearance", Value: "after-reject", Domain: ".example.com", Path: "/", Session: true},
		}, "UA")
		if m.SignedIn() || m.Jar().Value("sid") != "good" {
			t.Fatalf("syncFromBrowser bypassed Reject: signedIn=%v sid=%q", m.SignedIn(), m.Jar().Value("sid"))
		}
		_ = fb
	})

	t.Run("no session cookie name", func(t *testing.T) {
		m, _ := newManager(t)
		_ = m.Jar().Replace([]websession.Cookie{
			{Name: "auth", Value: "alice", Domain: ".example.com", Path: "/"},
			{Name: "XSRF-TOKEN", Value: "x1", Domain: ".example.com", Path: "/"},
		}, "UA", "Morgott", SourceWindow)

		// Rotated XSRF token with identical auth cookies succeeds.
		m.syncFromBrowser([]browser.Cookie{
			{Name: "auth", Value: "alice", Domain: ".example.com", Path: "/", Session: true},
			{Name: "XSRF-TOKEN", Value: "x2", Domain: ".example.com", Path: "/", Session: true},
		}, "UA")
		if m.Jar().Value("XSRF-TOKEN") != "x2" {
			t.Fatalf("XSRF sync failed: %q", m.Jar().Value("XSRF-TOKEN"))
		}

		// Changed auth cookie must NOT overwrite jar.
		m.syncFromBrowser([]browser.Cookie{
			{Name: "auth", Value: "bob", Domain: ".example.com", Path: "/", Session: true},
			{Name: "XSRF-TOKEN", Value: "x3", Domain: ".example.com", Path: "/", Session: true},
		}, "UA")
		if m.Jar().Value("auth") != "alice" {
			t.Fatalf("auth cookie changed without probe: %q", m.Jar().Value("auth"))
		}
	})

	t.Run("other non-auxiliary cookie changed alongside matching session cookie", func(t *testing.T) {
		m, _ := newManager(t)
		m.spec.SessionCookie = "nexusmods_session"
		_ = m.Jar().Replace([]websession.Cookie{
			{Name: "nexusmods_session", Value: "sess-1", Domain: ".nexusmods.com", Path: "/"},
			{Name: "member_id", Value: "111", Domain: ".nexusmods.com", Path: "/"},
			{Name: "cf_clearance", Value: "cf-1", Domain: ".nexusmods.com", Path: "/"},
			{Name: "XSRF-TOKEN", Value: "xsrf-1", Domain: ".nexusmods.com", Path: "/"},
		}, "UA", "Morgott", SourceWindow)

		// Updating auxiliary cookies (cf_clearance, XSRF-TOKEN, csrftoken) with identical
		// non-auxiliary cookies succeeds cleanly.
		m.syncFromBrowser([]browser.Cookie{
			{Name: "nexusmods_session", Value: "sess-1", Domain: ".nexusmods.com", Path: "/", Session: true},
			{Name: "member_id", Value: "111", Domain: ".nexusmods.com", Path: "/", Session: true},
			{Name: "cf_clearance", Value: "cf-2", Domain: ".nexusmods.com", Path: "/", Session: true},
			{Name: "XSRF-TOKEN", Value: "xsrf-2", Domain: ".nexusmods.com", Path: "/", Session: true},
			{Name: "csrftoken", Value: "csrf-1", Domain: ".nexusmods.com", Path: "/", Session: true},
		}, "UA")
		if m.Jar().Value("cf_clearance") != "cf-2" || m.Jar().Value("XSRF-TOKEN") != "xsrf-2" || m.Jar().Value("csrftoken") != "csrf-1" {
			t.Fatalf("auxiliary update failed: cf=%q xsrf=%q csrf=%q",
				m.Jar().Value("cf_clearance"), m.Jar().Value("XSRF-TOKEN"), m.Jar().Value("csrftoken"))
		}

		// Changing another non-auxiliary cookie (member_id) alongside the matching
		// SessionCookie must NOT overwrite the verified jar without probing.
		m.syncFromBrowser([]browser.Cookie{
			{Name: "nexusmods_session", Value: "sess-1", Domain: ".nexusmods.com", Path: "/", Session: true},
			{Name: "member_id", Value: "222", Domain: ".nexusmods.com", Path: "/", Session: true},
			{Name: "cf_clearance", Value: "cf-3", Domain: ".nexusmods.com", Path: "/", Session: true},
		}, "UA")
		if m.Jar().Value("member_id") != "111" || m.Jar().Value("cf_clearance") != "cf-2" {
			t.Fatalf("changed companion cookie overwrote jar: member_id=%q cf=%q",
				m.Jar().Value("member_id"), m.Jar().Value("cf_clearance"))
		}

		// Adding a new non-auxiliary cookie (pass_hash) alongside matching SessionCookie is refused.
		m.syncFromBrowser([]browser.Cookie{
			{Name: "nexusmods_session", Value: "sess-1", Domain: ".nexusmods.com", Path: "/", Session: true},
			{Name: "member_id", Value: "111", Domain: ".nexusmods.com", Path: "/", Session: true},
			{Name: "pass_hash", Value: "other-hash", Domain: ".nexusmods.com", Path: "/", Session: true},
			{Name: "cf_clearance", Value: "cf-4", Domain: ".nexusmods.com", Path: "/", Session: true},
		}, "UA")
		if m.Jar().Value("pass_hash") != "" || m.Jar().Value("cf_clearance") != "cf-2" {
			t.Fatalf("added companion cookie overwrote jar: pass_hash=%q cf=%q",
				m.Jar().Value("pass_hash"), m.Jar().Value("cf_clearance"))
		}

		// Removing a non-auxiliary cookie alongside matching SessionCookie is refused.
		m.syncFromBrowser([]browser.Cookie{
			{Name: "nexusmods_session", Value: "sess-1", Domain: ".nexusmods.com", Path: "/", Session: true},
			{Name: "cf_clearance", Value: "cf-5", Domain: ".nexusmods.com", Path: "/", Session: true},
		}, "UA")
		if m.Jar().Value("member_id") != "111" || m.Jar().Value("cf_clearance") != "cf-2" {
			t.Fatalf("removed companion cookie overwrote jar: member_id=%q cf=%q",
				m.Jar().Value("member_id"), m.Jar().Value("cf_clearance"))
		}
	})
}

func TestLoginTransientBounceAndProbeErrorDoNotReject(t *testing.T) {
	t.Run("transient visit error during interactive login", func(t *testing.T) {
		jar, err := websession.Open(filepath.Join(t.TempDir(), "p.json"))
		if err != nil {
			t.Fatal(err)
		}
		_ = jar.Replace([]websession.Cookie{{Name: "sid", Value: "stale", Domain: ".example.com", Path: "/"}}, "UA", "Morgott", SourceWindow)
		bb := &bounceBrowser{
			fakeBrowser: &fakeBrowser{},
			visitFn:     func(context.Context, string) error { return browser.ErrChallenge },
		}
		bb.signIn("stale")
		m := New(Spec{
			Platform: "p", LoginURL: "https://www.example.com/login", SilentRefreshURL: "https://www.example.com/sso",
			Domains: []string{"example.com"}, Probe: probe, Interval: 5 * time.Millisecond, Timeout: time.Second,
		}, jar, bb)
		l, err := m.Login(t.Context())
		if err != nil || !l.Window {
			t.Fatalf("interactive login = %+v, %v (want sign-in window)", l, err)
		}
		m.Cancel()
		if !m.SignedIn() {
			t.Fatal("transient Visit error during interactive Login called Reject()")
		}
	})

	t.Run("transient probe error after bounce during interactive login", func(t *testing.T) {
		jar, err := websession.Open(filepath.Join(t.TempDir(), "p.json"))
		if err != nil {
			t.Fatal(err)
		}
		_ = jar.Replace([]websession.Cookie{{Name: "sid", Value: "stale", Domain: ".example.com", Path: "/"}}, "UA", "Morgott", SourceWindow)
		bb := &bounceBrowser{
			fakeBrowser: &fakeBrowser{},
			visitFn:     func(context.Context, string) error { return nil },
		}
		bb.signIn("stale")
		var calls atomic.Int32
		m := New(Spec{
			Platform: "p", LoginURL: "https://www.example.com/login", SilentRefreshURL: "https://www.example.com/sso",
			Domains: []string{"example.com"}, Interval: 5 * time.Millisecond, Timeout: time.Second,
			Probe: func(context.Context, *websession.Jar) (string, error) {
				if calls.Add(1) == 1 {
					return "", fmt.Errorf("%w: expired", provider.ErrNotSignedIn)
				}
				return "", errors.New("temporary network outage")
			},
		}, jar, bb)
		l, err := m.Login(t.Context())
		if err != nil || !l.Window {
			t.Fatalf("interactive login = %+v, %v (want sign-in window)", l, err)
		}
		m.Cancel()
		if !m.SignedIn() {
			t.Fatal("transient post-bounce Probe error called Reject()")
		}
	})
}

func TestRestoreProbesSameTokenAfterSSOBounce(t *testing.T) {
	jar, err := websession.Open(filepath.Join(t.TempDir(), "p.json"))
	if err != nil {
		t.Fatal(err)
	}
	_ = jar.Replace([]websession.Cookie{{Name: "sid", Value: "same-cookie", Domain: ".example.com", Path: "/"}}, "UA", "Morgott", SourceWindow)
	var renewed atomic.Bool
	var probes atomic.Int32
	bb := &bounceBrowser{
		fakeBrowser: &fakeBrowser{},
		visitFn: func(context.Context, string) error {
			// Server renews session server-side without changing the cookie value.
			renewed.Store(true)
			return nil
		},
	}
	bb.signIn("same-cookie")
	m := New(Spec{
		Platform: "p", LoginURL: "https://www.example.com/login", SilentRefreshURL: "https://www.example.com/sso",
		Domains: []string{"example.com"}, SessionCookie: "sid",
		Probe: func(_ context.Context, j *websession.Jar) (string, error) {
			probes.Add(1)
			if j.Value("sid") == "same-cookie" && renewed.Load() {
				return "Morgott", nil
			}
			return "", fmt.Errorf("%w: expired server-side", provider.ErrNotSignedIn)
		},
	}, jar, bb)
	if err := m.Restore(t.Context()); err != nil {
		t.Fatalf("restore after same-cookie SSO renewal err = %v", err)
	}
	if !m.SignedIn() || !m.Status().LoggedIn || probes.Load() != 2 || bb.visits.Load() != 1 {
		t.Fatalf("after same-cookie SSO bounce: signedIn=%v status=%+v probes=%d visits=%d",
			m.SignedIn(), m.Status(), probes.Load(), bb.visits.Load())
	}
}
