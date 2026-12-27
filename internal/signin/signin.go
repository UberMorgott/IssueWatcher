// Package signin is the generic «Подключить» of the native mod platforms
// (docs/ARCHITECTURE.md → Native mod platforms): (1) the stored session is
// valid → connected silently; (2) our browser profile is already signed in
// (headless) → its cookies are captured; (3) else a visible window of the
// installed browser shows the platform's sign-in page, polled every 2 s up to
// 10 min, captured, closed. «Выйти» clears the stored session and the
// profile's cookies/storage of that platform, so no silent capture undoes it.
package signin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/UberMorgott/issuewatcher/internal/browser"
	"github.com/UberMorgott/issuewatcher/internal/provider"
	"github.com/UberMorgott/issuewatcher/internal/websession"
)

// Browser is the part of *browser.Browser a sign-in uses.
type Browser interface {
	Cookies(ctx context.Context, domains []string) ([]browser.Cookie, error)
	OpenWindow(ctx context.Context, u string) error
	WindowOpen(ctx context.Context) bool
	ClearSite(ctx context.Context, domains, origins []string) error
	UserAgent() string
	Name() string
	Stop()
}

// Probe checks a candidate session and returns its account; an error that
// is provider.ErrNotSignedIn means "not signed in (yet)".
type Probe func(ctx context.Context, jar *websession.Jar) (string, error)

// Spec is one platform's sign-in.
type Spec struct {
	Platform string
	LoginURL string
	// SilentRefreshURL, when set (else LoginURL), is visited headlessly in the
	// persistent browser profile during Restore when static cookies fail
	// verification, so SSO / remember-me cookies can renew the session.
	SilentRefreshURL string
	Domains          []string // cookie domains captured and cleared
	Origins          []string // storage cleared on «Выйти»
	Probe            Probe
	// SessionCookie is the cookie that carries the sign-in ("" = any live
	// cookie): once it expires the session is gone, whatever tracking or
	// Cloudflare cookies outlive it.
	SessionCookie string
	Interval      time.Duration // default 2 s
	Timeout       time.Duration // default 10 min
	Log           *slog.Logger
}

// Session sources (provider.Login.Source).
const (
	SourceWindow  = "window"
	SourceProfile = "profile"
	SourceStored  = "stored"
)

type restoreCall struct {
	done chan struct{}
	err  error
}

// Manager runs one platform's sign-ins; transitions are serialized.
//
// One attempt at a time: a «Подключить» registers its attempt (cancel + done)
// before the first probe, so Cancel / «Выйти» stops the whole lifecycle
// (stored probe, profile capture, window) and waits for it; a second
// «Подключить» joins the running one. Each attempt carries the epoch it began
// in: Cancel bumps it, and a session is only stored while it is unchanged.
type Manager struct {
	spec  Spec
	jar   *websession.Jar
	br    Browser
	lease *lease
	gate  chan struct{} // one attempt's checks at a time

	restoreMu sync.Mutex // singleflight deduplication for Restore
	restoring *restoreCall

	mu             sync.Mutex
	epoch          uint64 // bumped by Cancel: an older attempt stores nothing
	waiting        bool
	signedOut      bool   // explicit logout blocks background restore until the next Login
	rejected       bool   // the site refused the stored session before its local expiry
	rejectedToken  string // session token that was refused; never silently re-captured
	onWindowSignIn func()
	cancel         context.CancelFunc
	detail         string // why the last window sign-in ended without a session
	done           chan struct{}
}

// lease is one browser's sign-in window. The native engines share one
// browser profile, which runs one window at a time: the platform whose window
// sign-in holds it keeps it until that sign-in ends, and another platform's
// «Подключить» neither stops nor replaces it.
type lease struct {
	mu    sync.Mutex
	owner *Manager
}

var leases sync.Map // Browser → *lease

func leaseOf(br Browser) *lease {
	v, _ := leases.LoadOrStore(br, &lease{})
	l, _ := v.(*lease) // only *lease is stored
	return l
}

// take makes m the window's owner; else it returns the current one.
func (l *lease) take(m *Manager) (*Manager, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.owner != nil && l.owner != m {
		return l.owner, false
	}
	l.owner = m
	return nil, true
}

func (l *lease) release(m *Manager) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.owner == m {
		l.owner = nil
	}
}

// New creates the manager of spec over jar and the shared browser.
func New(spec Spec, jar *websession.Jar, br Browser) *Manager {
	if spec.Interval <= 0 {
		spec.Interval = 2 * time.Second
	}
	if spec.Timeout <= 0 {
		spec.Timeout = 10 * time.Minute
	}
	if spec.Log == nil {
		spec.Log = slog.New(slog.DiscardHandler)
	}
	m := &Manager{spec: spec, jar: jar, br: br, lease: leaseOf(br), gate: make(chan struct{}, 1)}
	if reg, ok := br.(interface {
		RegisterSync(origins, domains []string, fn func([]browser.Cookie, string))
	}); ok && len(spec.Origins) > 0 && len(spec.Domains) > 0 {
		reg.RegisterSync(spec.Origins, spec.Domains, m.syncFromBrowser)
	}
	return m
}

// SyncCookies updates the stored jar from the browser profile's live cookies
// when a verified session is already stored (used to pick up rotated XSRF or
// clearance cookies without re-probing).
func (m *Manager) SyncCookies(ctx context.Context) {
	if m == nil || m.br == nil {
		return
	}
	cks, err := m.br.Cookies(ctx, m.spec.Domains)
	if err != nil || len(cks) == 0 {
		return
	}
	m.syncFromBrowser(cks, m.br.UserAgent())
}

func (m *Manager) isAuxiliaryCookie(name string) bool {
	if m.spec.SessionCookie != "" && strings.EqualFold(name, m.spec.SessionCookie) {
		return false
	}
	switch strings.ToLower(name) {
	case "xsrf-token", "x-xsrf-token", "csrftoken", "csrf_token", "cf_clearance", "__cf_bm", "_cfuvid":
		return true
	}
	return false
}

// sameSession reports whether cand carries the same verified session identity
// as cur so auxiliary cookie rotation can sync without re-probing.
func (m *Manager) sameSession(cur, cand *websession.Jar) bool {
	if m.spec.SessionCookie != "" {
		tok := cur.Value(m.spec.SessionCookie)
		if tok == "" || !cur.Live(m.spec.SessionCookie) || !cand.Live(m.spec.SessionCookie) || cand.Value(m.spec.SessionCookie) != tok {
			return false
		}
	}
	now := time.Now()
	authMap := func(cks []websession.Cookie) map[string]string {
		out := make(map[string]string, len(cks))
		for _, c := range cks {
			if m.isAuxiliaryCookie(c.Name) {
				continue
			}
			if !c.Expires.IsZero() && !c.Expires.After(now) {
				continue
			}
			if c.Value != "" {
				out[c.Name+"\x00"+strings.ToLower(c.Domain)+"\x00"+c.Path] = c.Value
			}
		}
		return out
	}
	a, b := authMap(cur.Cookies()), authMap(cand.Cookies())
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// mergeAuxiliaryCookies keeps non-auxiliary cookies from cur intact and updates
// only safe auxiliary cookies from cand.
func (m *Manager) mergeAuxiliaryCookies(cur, cand []websession.Cookie) []websession.Cookie {
	out := make([]websession.Cookie, 0, len(cur))
	for _, c := range cur {
		if !m.isAuxiliaryCookie(c.Name) {
			out = append(out, c)
		}
	}
	for _, c := range cand {
		if m.isAuxiliaryCookie(c.Name) {
			out = append(out, c)
		}
	}
	return out
}

func (m *Manager) syncFromBrowser(cks []browser.Cookie, ua string) {
	if len(cks) == 0 {
		return
	}
	m.mu.Lock()
	if m.signedOut || m.waiting || m.rejected {
		m.mu.Unlock()
		return
	}
	epoch := m.epoch
	m.mu.Unlock()
	account := m.jar.Account()
	if account == "" {
		return
	}
	conv := websession.FromBrowser(cks)
	cand := websession.Memory(conv, ua)
	if !m.sameSession(m.jar, cand) {
		return
	}
	if slices.Equal(m.jar.Cookies(), m.mergeAuxiliaryCookies(m.jar.Cookies(), conv)) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.epoch != epoch || m.signedOut || m.waiting || m.rejected {
		return
	}
	if m.jar.Account() != account || !m.sameSession(m.jar, cand) {
		return
	}
	merged := m.mergeAuxiliaryCookies(m.jar.Cookies(), conv)
	if slices.Equal(m.jar.Cookies(), merged) {
		return
	}
	_ = m.jar.Replace(merged, cmp(ua, m.jar.UserAgent()), account, cmp(m.jar.Source(), SourceProfile))
}

// Jar is the stored session.
func (m *Manager) Jar() *websession.Jar { return m.jar }

// SignedIn reports whether the stored session is still live (no network).
func (m *Manager) SignedIn() bool {
	m.mu.Lock()
	unavailable := m.signedOut || m.rejected
	m.mu.Unlock()
	if unavailable {
		return false
	}
	if m.spec.SessionCookie == "" {
		return !m.jar.Empty()
	}
	return m.jar.Live(m.spec.SessionCookie)
}

// Reject marks the current stored session refused by the site (e.g. HTTP 401/419)
// so Status reports signed out at once and Restore/Login will not silently
// re-capture the exact same rejected cookie from the browser profile.
func (m *Manager) Reject() {
	tok := m.sessionToken(m.jar)
	m.mu.Lock()
	m.rejected = true
	m.rejectedToken = tok
	m.mu.Unlock()
}

func (m *Manager) sessionToken(j *websession.Jar) string {
	if m.spec.SessionCookie != "" {
		return j.Value(m.spec.SessionCookie)
	}
	cks := j.Cookies()
	if len(cks) == 0 {
		return ""
	}
	parts := make([]string, 0, len(cks))
	for _, c := range cks {
		if c.Value != "" {
			parts = append(parts, c.Name+"="+c.Value)
		}
	}
	slices.Sort(parts)
	return strings.Join(parts, "\x00")
}

func (m *Manager) isRejectedToken(cand *websession.Jar) bool {
	m.mu.Lock()
	rej, tok := m.rejected, m.rejectedToken
	m.mu.Unlock()
	return rej && tok != "" && m.sessionToken(cand) == tok
}

// Why a sign-in ended without a session (provider.Login.Detail); the
// dashboard maps each to its own text (api.LoginDetailCode).
const (
	DetailCancelled    = "вход отменён"
	DetailTimeout      = "время входа истекло"
	DetailWindowClosed = "окно входа закрыто"
	DetailBusy         = "окно входа уже открыто для другой площадки" // + ": <platform>"
)

const detailCancelled = DetailCancelled

// Login implements the three-step «Подключить»; a window sign-in returns
// at once with InProgress (Status reports its end).
func (m *Manager) Login(ctx context.Context) (provider.Login, error) {
	return m.attempt(ctx, true)
}

// Restore checks the saved sign-in and the app's own profile (bouncing
// SilentRefreshURL headlessly if needed) without opening a window. Concurrent
// callers share one in-flight restore.
func (m *Manager) Restore(ctx context.Context) error {
	if m.spec.Probe == nil {
		return nil
	}
	m.restoreMu.Lock()
	if c := m.restoring; c != nil {
		m.restoreMu.Unlock()
		select {
		case <-c.done:
			return c.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c := &restoreCall{done: make(chan struct{})}
	m.restoring = c
	m.restoreMu.Unlock()

	rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer func() {
		cancel()
		m.restoreMu.Lock()
		m.restoring = nil
		m.restoreMu.Unlock()
		close(c.done)
	}()
	_, c.err = m.attempt(rctx, false)
	return c.err
}

// OnWindowSignIn registers the completion handler before the manager is used.
func (m *Manager) OnWindowSignIn(f func()) { m.onWindowSignIn = f }

func (m *Manager) attempt(ctx context.Context, interactive bool) (provider.Login, error) {
	m.mu.Lock()
	epoch := m.epoch
	m.mu.Unlock()
	select { // a parallel «Подключить» waits for the running checks, then joins
	case m.gate <- struct{}{}:
	case <-ctx.Done():
		return provider.Login{}, ctx.Err()
	}
	defer func() { <-m.gate }()
	m.mu.Lock()
	switch {
	case m.waiting:
		m.mu.Unlock()
		return m.windowState(), nil
	case m.epoch != epoch || (!interactive && m.signedOut):
		m.mu.Unlock()
		return provider.Login{Detail: detailCancelled}, nil
	}
	if interactive {
		m.detail, m.signedOut = "", false
	}
	actx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	m.cancel, m.done = cancel, done
	m.mu.Unlock()
	defer func() {
		cancel()
		m.mu.Lock()
		if m.done == done { // not handed over to a window sign-in
			m.cancel, m.done = nil, nil
		}
		m.mu.Unlock()
		close(done)
	}()
	return m.login(actx, epoch, interactive)
}

// isTransient reports errors that must never trigger Reject (challenges, timeouts, cancellations).
func isTransient(err error) bool {
	return errors.Is(err, websession.ErrChallenge) || errors.Is(err, browser.ErrChallenge) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// isAuthRefusal reports a confirmed platform authentication refusal.
func isAuthRefusal(err error) bool {
	return (errors.Is(err, provider.ErrNotSignedIn) || errors.Is(err, provider.ErrRelogin)) && !isTransient(err)
}

func (m *Manager) login(ctx context.Context, epoch uint64, interactive bool) (provider.Login, error) {
	// (1) the stored session.
	var (
		storedUnauth bool
		storedToken  string
	)
	if m.SignedIn() && m.spec.Probe != nil {
		acc, err := m.spec.Probe(ctx, m.jar)
		switch {
		case err == nil:
			if ok, err := m.store(epoch, func() error { return m.jar.SetAccount(acc) }); err != nil {
				return provider.Login{}, err
			} else if !ok {
				return provider.Login{Detail: detailCancelled}, nil
			}
			return provider.Login{LoggedIn: true, Account: acc, Source: cmp(m.jar.Source(), SourceStored)}, nil
		case !isAuthRefusal(err):
			return provider.Login{}, err
		default:
			// Defer Reject until silent profile capture and headless bounce fail definitively.
			storedUnauth = true
			storedToken = m.sessionToken(m.jar)
		}
	}
	if m.br == nil {
		if storedUnauth && m.current(epoch) {
			m.Reject()
		}
		return provider.Login{}, browser.ErrNoBrowser
	}
	// (2) our profile is already signed in.
	acc, ok, hadCookies, err := m.capture(ctx, SourceProfile, epoch, storedToken)
	if err != nil {
		return provider.Login{}, err
	}
	if ok {
		return provider.Login{LoggedIn: true, Account: acc, Source: SourceProfile, Browser: m.br.Name()}, nil
	}
	// (2b) silent headless bounce so SSO / remember-me cookies can renew the session.
	bounceFailed := false
	bounceURL := cmp(m.spec.SilentRefreshURL, m.spec.LoginURL)
	if v, canVisit := m.br.(interface{ Visit(context.Context, string) error }); canVisit && bounceURL != "" &&
		(storedUnauth || hadCookies || len(m.jar.Cookies()) > 0) && m.current(epoch) {
		if verr := v.Visit(ctx, bounceURL); verr != nil {
			bounceFailed = true
			if !interactive {
				return provider.Login{}, verr
			}
			m.spec.Log.Debug("silent refresh bounce failed", "platform", m.spec.Platform, "err", verr)
		} else {
			// Server-side SSO renewal may keep the same cookie value; always probe after bounce.
			acc, ok, _, err = m.capture(ctx, SourceProfile, epoch, "")
			if err != nil {
				bounceFailed = true
				if !interactive {
					return provider.Login{}, err
				}
				m.spec.Log.Debug("silent refresh probe failed", "platform", m.spec.Platform, "err", err)
			} else if ok {
				return provider.Login{LoggedIn: true, Account: acc, Source: SourceProfile, Browser: m.br.Name()}, nil
			}
		}
	}
	if storedUnauth && !bounceFailed && m.current(epoch) {
		m.Reject()
	}
	if !interactive {
		return provider.Login{}, nil
	}
	if !m.current(epoch) {
		return provider.Login{Detail: detailCancelled}, nil
	}
	// (3) the visible sign-in window, unless another platform's is open.
	if owner, ok := m.lease.take(m); !ok {
		return provider.Login{Detail: DetailBusy + ": " + owner.spec.Platform}, nil
	}
	m.br.Stop() // one profile: headless ends before the window opens
	if err := m.br.OpenWindow(ctx, m.spec.LoginURL); err != nil {
		m.lease.release(m)
		return provider.Login{}, fmt.Errorf("%s: open the sign-in window: %w", m.spec.Platform, err)
	}
	wctx, wcancel := context.WithTimeout(context.WithoutCancel(ctx), m.spec.Timeout)
	wdone := make(chan struct{})
	m.mu.Lock()
	if m.epoch != epoch { // cancelled while the window opened
		m.mu.Unlock()
		wcancel()
		m.br.Stop()
		m.lease.release(m)
		return provider.Login{Detail: detailCancelled}, nil
	}
	m.waiting, m.cancel, m.done = true, wcancel, wdone
	m.mu.Unlock()
	m.spec.Log.Info("sign-in window opened", "platform", m.spec.Platform, "browser", m.br.Name())
	go m.wait(wctx, wcancel, wdone, epoch)
	l := m.windowState()
	l.Window = true
	return l, nil
}

// current reports whether the attempt of epoch is still wanted.
func (m *Manager) current(epoch uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.epoch == epoch
}

// store runs f (a jar write) unless the attempt of epoch was cancelled; the
// check and the write are atomic with Cancel's epoch bump.
func (m *Manager) store(epoch uint64, f func() error) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.epoch != epoch {
		return false, nil
	}
	err := f()
	if err == nil {
		m.rejected = false
		m.rejectedToken = ""
	}
	return true, err
}

func (m *Manager) windowState() provider.Login {
	return provider.Login{InProgress: true, Via: "window", ViaBrowser: m.br.Name(), Detail: "Войдите в открывшемся окне браузера"}
}

// capture probes the profile's cookies and stores them when signed in (and
// the attempt of epoch is still current). hadCookies reports whether the
// profile held any cookies for the platform's domains.
func (m *Manager) capture(ctx context.Context, source string, epoch uint64, skipToken string) (string, bool, bool, error) {
	cks, err := m.br.Cookies(ctx, m.spec.Domains)
	if err != nil {
		return "", false, false, err
	}
	if len(cks) == 0 {
		return "", false, false, nil
	}
	cand := websession.Memory(websession.FromBrowser(cks), m.br.UserAgent())
	if m.spec.SessionCookie != "" && !cand.Live(m.spec.SessionCookie) {
		return "", false, true, nil
	}
	if m.isRejectedToken(cand) || (skipToken != "" && m.sessionToken(cand) == skipToken) {
		return "", false, true, nil
	}
	acc, err := m.spec.Probe(ctx, cand)
	switch {
	case isAuthRefusal(err):
		return "", false, true, nil
	case err != nil:
		return "", false, true, err
	}
	ok, err := m.store(epoch, func() error { return m.jar.Replace(cand.Cookies(), cand.UserAgent(), acc, source) })
	if err != nil || !ok {
		return "", false, true, err
	}
	m.spec.Log.Info("session captured", "platform", m.spec.Platform, "source", source, "account", acc)
	return acc, true, true, nil
}

func (m *Manager) wait(ctx context.Context, cancel context.CancelFunc, done chan struct{}, epoch uint64) {
	defer close(done)
	defer cancel()
	detail := ""
	defer func() {
		m.br.Stop() // the window closes; reads start headless again
		m.lease.release(m)
		m.mu.Lock()
		m.waiting, m.cancel, m.done, m.detail = false, nil, nil, detail
		connected := detail == "" && m.epoch == epoch
		m.mu.Unlock()
		if connected && m.onWindowSignIn != nil {
			m.onWindowSignIn()
		}
	}()
	t := time.NewTicker(m.spec.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				detail = DetailTimeout
			} else {
				detail = detailCancelled
			}
			return
		case <-t.C:
		}
		if !m.br.WindowOpen(ctx) {
			detail = DetailWindowClosed
			return
		}
		pctx, pcancel := context.WithTimeout(ctx, 30*time.Second)
		_, ok, _, err := m.capture(pctx, SourceWindow, epoch, "")
		pcancel()
		if err != nil {
			m.spec.Log.Debug("sign-in probe failed", "platform", m.spec.Platform, "err", err)
		}
		if ok {
			return
		}
	}
}

// Status is the stored session (no network) or the window sign-in in progress.
func (m *Manager) Status() provider.Login {
	m.mu.Lock()
	waiting, detail := m.waiting, m.detail
	m.mu.Unlock()
	if waiting {
		return m.windowState()
	}
	if m.SignedIn() && m.jar.Account() != "" {
		return provider.Login{LoggedIn: true, Account: m.jar.Account(), Source: cmp(m.jar.Source(), SourceStored)}
	}
	return provider.Login{Detail: detail}
}

// Cancel stops the running attempt (its checks or its waiting window, which
// closes) and waits for it to end; nothing it still probes is stored.
func (m *Manager) Cancel() {
	m.mu.Lock()
	m.epoch++
	cancel, done := m.cancel, m.done
	m.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

// Logout clears the stored session and the profile's cookies and storage of
// the platform.
func (m *Manager) Logout(ctx context.Context) error {
	m.mu.Lock()
	m.signedOut = true
	m.rejected = false
	m.rejectedToken = ""
	m.mu.Unlock()
	m.Cancel()
	if err := m.jar.Clear(); err != nil {
		return err
	}
	if err := m.br.ClearSite(ctx, m.spec.Domains, m.spec.Origins); err != nil && !errors.Is(err, browser.ErrNoBrowser) {
		return fmt.Errorf("%s: clear the browser profile: %w", m.spec.Platform, err)
	}
	m.spec.Log.Info("signed out", "platform", m.spec.Platform)
	return nil
}

func cmp(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
