package github

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/UberMorgott/issuewatcher/internal/provider"
	"github.com/UberMorgott/issuewatcher/internal/provider/github/githubtest"
)

var t0 = time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)

func seed(gh *githubtest.Server) {
	gh.Mu.Lock()
	defer gh.Mu.Unlock()
	gh.Repos = []string{"octo/app", "octo/lib"}
	for i := 1; i <= 5; i++ {
		gh.Issues = append(gh.Issues, &githubtest.Issue{
			ID: "I_" + string(rune('0'+i)), Repo: "octo/app", Number: i, Title: "issue", Author: "alice",
			Open: i != 3, Labels: []string{"bug"}, CreatedAt: t0, UpdatedAt: t0.Add(time.Duration(i) * time.Hour),
			ClosedAt: t0.Add(time.Hour),
			Comments: []githubtest.Comment{{ID: "C_" + string(rune('0'+i)), Author: "bob", Body: "hi", CreatedAt: t0}},
		})
	}
}

func TestProviderListsReposAndPagesIssues(t *testing.T) {
	gh := githubtest.New(t)
	seed(gh)
	a := newAuth(t, gh)
	signIn(t, gh, a)
	p := NewProvider(a)

	acc, err := p.Account(t.Context())
	if err != nil || acc != githubtest.Login {
		t.Fatalf("account %q %v", acc, err)
	}
	projects, err := p.ListProjects(t.Context())
	if err != nil || len(projects) != 2 || projects[0].ExternalID != "octo/app" {
		t.Fatalf("projects %+v %v", projects, err)
	}
	items, err := p.SyncItems(t.Context(), projects[0], time.Time{})
	if err != nil || len(items) != 5 { // 3 fake pages of 2
		t.Fatalf("items %d %v", len(items), err)
	}
	if it := items[2]; it.Open || it.ClosedAt.IsZero() || it.RawStatus != "closed" || len(it.Comments) != 1 ||
		it.Labels[0] != "bug" || it.Author != "alice" {
		t.Fatalf("closed item %+v", it)
	}
	// Incremental: only issues updated at/after since.
	items, err = p.SyncItems(t.Context(), projects[0], t0.Add(4*time.Hour))
	if err != nil || len(items) != 2 {
		t.Fatalf("since: %d %v", len(items), err)
	}
}

// Pull requests share the REST issues and comments endpoints; they are not
// synced, so a PR and a PR comment in the since window must not reach the
// targeted issue(number:) fetch, and a PR number that gets there anyway only
// skips itself.
func TestChangeCheckSkipsPullRequests(t *testing.T) {
	gh := githubtest.New(t)
	seed(gh)
	t1 := t0.Add(11 * time.Hour)
	gh.Mu.Lock()
	is := gh.Issues[1] // octo/app#2
	is.Comments = append(is.Comments, githubtest.Comment{ID: "C_new", Author: "bob", Body: "more", CreatedAt: t1})
	is.UpdatedAt = t1
	gh.PullRequests = []*githubtest.Issue{{Repo: "octo/app", Number: 9, UpdatedAt: t1,
		Comments: []githubtest.Comment{{ID: "C_pr", Author: "bob", Body: "lgtm", CreatedAt: t1}}}}
	gh.Mu.Unlock()
	a := newAuth(t, gh)
	signIn(t, gh, a)
	p := NewProvider(a)
	project := provider.Project{ExternalID: "octo/app"}

	st := provider.PollState{IssuesSince: t0.Add(10 * time.Hour), CommentsSince: t0.Add(10 * time.Hour)}
	ch, err := p.DetectChanges(t.Context(), project, &st)
	if err != nil || len(ch.Numbers) != 1 || ch.Numbers[0] != 2 {
		t.Fatalf("changes %+v %v, want only #2", ch, err)
	}
	if !st.IssuesSince.Equal(t1) || !st.CommentsSince.Equal(t1) {
		t.Fatalf("since not advanced past the PR: %+v", st)
	}

	items, err := p.FetchChanged(t.Context(), project, []int{2, 9})
	sk, ok := errors.AsType[*provider.SkippedError](err)
	if !ok || len(sk.Items) != 1 || sk.Items[9] == nil {
		t.Fatalf("err %v, want #9 skipped", err)
	}
	if len(items) != 1 || items[0].Number != 2 || len(items[0].Comments) != 2 {
		t.Fatalf("items %+v", items)
	}
}

func TestProviderReply(t *testing.T) {
	gh := githubtest.New(t)
	seed(gh)
	a := newAuth(t, gh)
	signIn(t, gh, a)
	c, err := NewProvider(a).Reply(t.Context(), "I_1", "thanks")
	if err != nil || c.Body != "thanks" || c.Author != githubtest.Login || c.ExternalID == "" {
		t.Fatalf("reply %+v %v", c, err)
	}
}

// The release run's close step and reply probe: IssueStatus reads the state
// and comments, CloseIssue closes as completed (closing twice is fine).
func TestProviderCloseIssueAndStatus(t *testing.T) {
	gh := githubtest.New(t)
	seed(gh)
	a := newAuth(t, gh)
	signIn(t, gh, a)
	p := NewProvider(a)
	if _, err := p.Reply(t.Context(), "I_1", "Fixed in v1.0.1.\n<!-- issuewatcher:reply:3:1 -->"); err != nil {
		t.Fatal(err)
	}
	open, comments, err := p.IssueStatus(t.Context(), "I_1")
	if err != nil || !open || len(comments) == 0 || !strings.Contains(comments[len(comments)-1].Body, "issuewatcher:reply:3:1") ||
		comments[len(comments)-1].Author != githubtest.Login {
		t.Fatalf("status %v %v %+v", open, err, comments)
	}
	for range 2 {
		if err := p.CloseIssue(t.Context(), "I_1"); err != nil {
			t.Fatal(err)
		}
	}
	if open, _, err := p.IssueStatus(t.Context(), "I_1"); err != nil || open {
		t.Fatalf("after close: open %v %v", open, err)
	}
	if _, _, err := p.IssueStatus(t.Context(), "I_missing"); !errors.Is(err, ErrNotIssue) {
		t.Fatalf("missing: %v", err)
	}
}

// The regression breaker's collaborator check: the issue author's association.
func TestProviderIssueAuthorAssociation(t *testing.T) {
	gh := githubtest.New(t)
	seed(gh)
	gh.Mu.Lock()
	gh.Issues[0].Association = "COLLABORATOR"
	id := gh.Issues[0].ID
	gh.Mu.Unlock()
	a := newAuth(t, gh)
	signIn(t, gh, a)
	p := NewProvider(a)
	if as, err := p.IssueAuthorAssociation(t.Context(), id); err != nil || as != "COLLABORATOR" || !Collaborator(as) {
		t.Fatalf("association %q %v", as, err)
	}
	if Collaborator("NONE") || Collaborator("CONTRIBUTOR") || !Collaborator("OWNER") || !Collaborator("MEMBER") {
		t.Fatal("Collaborator")
	}
	if _, err := p.IssueAuthorAssociation(t.Context(), "I_missing"); !errors.Is(err, ErrNotIssue) {
		t.Fatalf("missing: %v", err)
	}
}

func TestProviderUnauthorizedSignsOut(t *testing.T) {
	gh := githubtest.New(t)
	a := newAuth(t, gh)
	signIn(t, gh, a)
	gh.RevokeAccess()
	gh.RevokeRefresh()
	_, err := NewProvider(a).ListProjects(t.Context())
	if !errors.Is(err, provider.ErrNotSignedIn) || !errors.Is(err, provider.ErrRelogin) {
		t.Fatalf("revoked: %v", err)
	}
	if a.Login() != "" {
		t.Fatal("token kept after 401")
	}
}

func TestProvider401SilentRefreshAndRetry(t *testing.T) {
	gh := githubtest.New(t)
	seed(gh)
	a := newAuth(t, gh)
	tok := signIn(t, gh, a)
	p := NewProvider(a)

	// Access token revoked while refresh token is still valid: do() refreshes silently.
	gh.RevokeAccess()
	projects, err := p.ListProjects(t.Context())
	if err != nil || len(projects) != 2 {
		t.Fatalf("do after 401: %+v %v", projects, err)
	}
	if r, _ := gh.Counts(); r != 1 {
		t.Fatalf("refreshes = %d, want 1", r)
	}
	if a.Login() != githubtest.Login {
		t.Fatal("logged out on recoverable 401")
	}
	if got, err := a.AccessToken(t.Context()); err != nil || got == tok.AccessToken {
		t.Fatalf("token not rotated: %q %v", got, err)
	}

	// Same for conditional GET (DetectChanges).
	gh.RevokeAccess()
	var st provider.PollState
	if _, err := p.DetectChanges(t.Context(), provider.Project{ExternalID: "octo/app"}, &st); err != nil {
		t.Fatalf("conditional after 401: %v", err)
	}
	if r, _ := gh.Counts(); r != 2 {
		t.Fatalf("refreshes after conditional = %d, want 2", r)
	}
}

func TestProvider401ConcurrentDeduplicatesRefresh(t *testing.T) {
	gh := githubtest.New(t)
	seed(gh)
	a := newAuth(t, gh)
	signIn(t, gh, a)
	p := NewProvider(a)
	gh.RevokeAccess()

	const n = 6
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Go(func() {
			projects, err := p.ListProjects(t.Context())
			if err != nil {
				errs <- err
				return
			}
			if len(projects) != 2 {
				errs <- errors.New("unexpected project count")
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent 401 failed: %v", err)
	}
	if r, _ := gh.Counts(); r != 1 {
		t.Fatalf("concurrent 401 refreshes = %d, want 1", r)
	}
}

type failRefreshOnce struct {
	next   http.RoundTripper
	failed atomic.Bool
}

func (f *failRefreshOnce) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/login/oauth/access_token" && !f.failed.Swap(true) {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Body:       io.NopCloser(strings.NewReader("try later")),
			Header:     make(http.Header),
		}, nil
	}
	return f.next.RoundTrip(r)
}

func TestProvider401TransientRefreshKeepsToken(t *testing.T) {
	gh := githubtest.New(t)
	seed(gh)
	a := newAuth(t, gh)
	signIn(t, gh, a)
	a.HTTP = &http.Client{Transport: &failRefreshOnce{next: gh.Client().Transport}}
	p := NewProvider(a)
	gh.RevokeAccess()

	_, err := p.ListProjects(t.Context())
	if err == nil || errors.Is(err, provider.ErrNotSignedIn) || errors.Is(err, provider.ErrRelogin) {
		t.Fatalf("transient 503 err = %v, want transient error (not signed out)", err)
	}
	if a.Login() != githubtest.Login {
		t.Fatal("transient refresh failure wiped stored login/refresh token")
	}

	// Next call recovers using the preserved refresh token.
	projects, err := p.ListProjects(t.Context())
	if err != nil || len(projects) != 2 {
		t.Fatalf("recovery after transient 503: %+v %v", projects, err)
	}
	if r, _ := gh.Counts(); r != 1 {
		t.Fatalf("refreshes = %d, want 1", r)
	}
}

func TestCanWriteProject(t *testing.T) {
	gh := githubtest.New(t)
	seed(gh)
	a := newAuth(t, gh)
	now := t0
	a.Now = func() time.Time { return now }
	signIn(t, gh, a)
	p := NewProvider(a)

	installCalls := func() int {
		n := 0
		for _, c := range gh.Calls() {
			if c.Path == "/user/installations" {
				n++
			}
		}
		return n
	}

	ok, err := p.CanWriteProject(t.Context(), "OCTO/APP")
	if err != nil || !ok {
		t.Fatalf("installed repo (mixed case): %v %v", ok, err)
	}
	ok, err = p.CanWriteProject(t.Context(), "AdvizeGH/Advize_ValheimMods")
	if err != nil || ok {
		t.Fatalf("third-party repo: %v %v", ok, err)
	}
	if n := installCalls(); n != 1 {
		t.Fatalf("installations fetched %d times within TTL, want 1", n)
	}

	// Cache expires after writeCacheTTL.
	gh.Mu.Lock()
	gh.Repos = append(gh.Repos, "AdvizeGH/Advize_ValheimMods")
	gh.Mu.Unlock()
	now = now.Add(writeCacheTTL + time.Second)
	ok, err = p.CanWriteProject(t.Context(), "AdvizeGH/Advize_ValheimMods")
	if err != nil || !ok {
		t.Fatalf("after TTL expiry: %v %v", ok, err)
	}
	if n := installCalls(); n != 2 {
		t.Fatalf("installations fetched %d times after TTL, want 2", n)
	}

	// Logout + re-login invalidates cache immediately even within TTL.
	gh.Mu.Lock()
	gh.Repos = []string{"octo/app"}
	gh.Mu.Unlock()
	if err := a.Logout(); err != nil {
		t.Fatal(err)
	}
	signIn(t, gh, a)
	ok, err = p.CanWriteProject(t.Context(), "AdvizeGH/Advize_ValheimMods")
	if err != nil || ok {
		t.Fatalf("after relogin: %v %v", ok, err)
	}
	if n := installCalls(); n != 3 {
		t.Fatalf("installations fetched %d times after relogin, want 3", n)
	}

	// ListProjects refreshes the CanWriteProject cache immediately within TTL.
	gh.Mu.Lock()
	gh.Repos = []string{"octo/newrepo"}
	gh.Mu.Unlock()
	if projects, err := p.ListProjects(t.Context()); err != nil || len(projects) != 1 {
		t.Fatalf("ListProjects: %+v %v", projects, err)
	}
	if n := installCalls(); n != 4 {
		t.Fatalf("installations after ListProjects = %d, want 4", n)
	}
	ok, err = p.CanWriteProject(t.Context(), "octo/newrepo")
	if err != nil || !ok {
		t.Fatalf("newly installed repo after ListProjects: %v %v", ok, err)
	}
	ok, err = p.CanWriteProject(t.Context(), "octo/app")
	if err != nil || ok {
		t.Fatalf("uninstalled repo after ListProjects: %v %v", ok, err)
	}
	if n := installCalls(); n != 4 {
		t.Fatalf("CanWriteProject re-fetched installations (%d != 4) instead of using ListProjects cache", n)
	}
}

type switchAccountOn401 struct {
	next    http.RoundTripper
	onMatch func(req *http.Request)
	calls   atomic.Int32
}

func (s *switchAccountOn401) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/graphql" {
		n := s.calls.Add(1)
		if s.onMatch != nil {
			s.onMatch(r)
		}
		if n == 1 || n == 2 {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Status:     "401 Unauthorized",
				Body:       io.NopCloser(strings.NewReader(`{"message":"Bad credentials"}`)),
				Header:     make(http.Header),
			}, nil
		}
	}
	return s.next.RoundTrip(r)
}

func TestProvider401AccountSwitchDoesNotRetryOrLogoutNewAccount(t *testing.T) {
	t.Run("first 401 after account switch does not retry mutation", func(t *testing.T) {
		gh := githubtest.New(t)
		seed(gh)
		a := newAuth(t, gh)
		signIn(t, gh, a)

		rt := &switchAccountOn401{
			next: gh.Client().Transport,
			onMatch: func(r *http.Request) {
				// Simulate switching to account B while account A's mutation is in flight.
				a.mu.Lock()
				a.token = &Token{AccessToken: "token-bob", RefreshToken: "refresh-bob", Login: "bob"}
				a.mu.Unlock()
			},
		}
		a.HTTP = &http.Client{Transport: rt}
		p := NewProvider(a)

		if _, err := p.Reply(t.Context(), "I_1", "alice comment"); !errors.Is(err, provider.ErrNotSignedIn) {
			t.Fatalf("reply across account switch err = %v, want ErrNotSignedIn", err)
		}
		if rt.calls.Load() != 1 {
			t.Fatalf("graphql calls = %d, want 1 (must not retry with bob's token)", rt.calls.Load())
		}
		if a.Login() != "bob" {
			t.Fatalf("active login = %q, want bob preserved", a.Login())
		}
	})

	t.Run("second 401 after account switch does not logout new account", func(t *testing.T) {
		gh := githubtest.New(t)
		seed(gh)
		a := newAuth(t, gh)
		signIn(t, gh, a)

		var hit int
		rt := &switchAccountOn401{
			next: gh.Client().Transport,
			onMatch: func(r *http.Request) {
				hit++
				if hit == 2 {
					// On the retried 401, user already switched to bob.
					_ = a.Logout()
					a.mu.Lock()
					a.token = &Token{AccessToken: "token-bob", RefreshToken: "refresh-bob", Login: "bob"}
					a.mu.Unlock()
				}
			},
		}
		a.HTTP = &http.Client{Transport: rt}
		p := NewProvider(a)

		if _, err := p.Reply(t.Context(), "I_1", "alice comment"); !errors.Is(err, provider.ErrNotSignedIn) {
			t.Fatalf("second 401 err = %v, want ErrNotSignedIn", err)
		}
		if rt.calls.Load() != 2 {
			t.Fatalf("graphql calls = %d, want 2", rt.calls.Load())
		}
		if a.Login() != "bob" {
			t.Fatalf("active login = %q, want bob preserved (second 401 must not log out new account)", a.Login())
		}
	})
}

func TestRateLimitGuard(t *testing.T) {
	c := &client{now: time.Now}
	c.remaining, c.reset, c.known = 10, time.Now().Add(time.Hour), true
	var rl *provider.RateLimitError
	if err := c.checkQuota(minRemaining); !errors.As(err, &rl) {
		t.Fatalf("low quota: %v", err)
	}
	if err := c.checkQuota(0); err != nil { // user actions still allowed
		t.Fatalf("reserve 0: %v", err)
	}
	c.reset = time.Now().Add(-time.Second)
	if err := c.checkQuota(minRemaining); err != nil {
		t.Fatalf("after reset: %v", err)
	}
}
