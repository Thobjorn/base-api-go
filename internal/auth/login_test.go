package auth_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"api/internal/actor"
	"api/internal/auth"
)

// me calls /auth/me as the browser and returns the status and the identity.
func (h *harness) me(t *testing.T) (int, identity) {
	t.Helper()
	resp, err := h.browser.Get(h.api.URL + "/auth/me")
	if err != nil {
		t.Fatalf("GET /auth/me: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		ID    string `json:"id"`
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode /auth/me: %v", err)
		}
	}
	return resp.StatusCode, identity{Subject: body.ID, Email: body.Email, Name: body.Name}
}

func TestLoginOpensASessionForTheSignedInUser(t *testing.T) {
	h := newHarness(t)

	landed := h.login(t)

	if landed.String() != h.frontend.URL+"/h" {
		t.Fatalf("landed on %s, want the post-login page without error", landed)
	}
	status, who := h.me(t)
	if status != http.StatusOK {
		t.Fatalf("GET /auth/me = %d after login, want 200", status)
	}
	if who != h.idp.user {
		t.Errorf("/auth/me = %+v, want %+v", who, h.idp.user)
	}
}

// The ID token proves who signed in; the profile comes from userinfo, the
// reference source, even when the provider also copies it into the ID token.
func TestProfileComesFromUserinfoRatherThanTheIDToken(t *testing.T) {
	h := newHarness(t)
	h.idp.set(func(p *fakeIdP) {
		p.idTokenProfile = &identity{Email: "former@example.com", Name: "Former Name"}
	})

	h.login(t)

	if _, who := h.me(t); who != h.idp.user {
		t.Errorf("/auth/me = %+v, want the userinfo profile %+v", who, h.idp.user)
	}
}

// A userinfo answer about another user (mix-up, compromised endpoint) must
// never give that user's profile to this session.
func TestUserinfoAboutAnotherUserRefusesTheLogin(t *testing.T) {
	h := newHarness(t)
	h.idp.set(func(p *fakeIdP) { p.userinfoSubject = "user-2" })

	landed := h.login(t)

	assertNoLogin(t, h, landed)
}

// A session never exists with a partial profile: without userinfo, no login.
func TestLoginFailsWhenUserinfoIsUnavailable(t *testing.T) {
	h := newHarness(t)
	h.idp.set(func(p *fakeIdP) { p.userinfoStatus = http.StatusServiceUnavailable })

	landed := h.login(t)

	assertNoLogin(t, h, landed)
	if !strings.Contains(h.logs.String(), "userinfo") {
		t.Error("the userinfo failure was not logged")
	}
}

// assertNoLogin checks that a login attempt left nothing behind: error page,
// no cookie, no stored session, no audit event.
func assertNoLogin(t *testing.T, h *harness, landed *url.URL) {
	t.Helper()
	if !landedWithError(landed) {
		t.Errorf("landed on %s, want auth_error=1", landed)
	}
	if h.sessionCookie() != nil {
		t.Error("a session cookie was set")
	}
	if n := h.store.count(); n != 0 {
		t.Errorf("%d session(s) stored, want 0", n)
	}
	if events := h.audit.events(); len(events) != 0 {
		t.Errorf("got %d audit event(s), want 0: %+v", len(events), events)
	}
	if status, _ := h.me(t); status != http.StatusUnauthorized {
		t.Errorf("GET /auth/me = %d, want 401", status)
	}
}

func TestSessionCookieIsHTTPSOnlyAndHiddenFromScripts(t *testing.T) {
	h := newHarness(t)
	client := h.noRedirect()

	// Follow the flow by hand up to the callback response.
	next := h.api.URL + "/auth/login"
	var callback *http.Response
	for range 5 {
		resp, err := client.Get(next)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if strings.HasPrefix(next, h.api.URL+"/auth/callback") {
			callback = resp
			break
		}
		next = resp.Header.Get("Location")
	}
	if callback == nil {
		t.Fatal("the flow never reached /auth/callback")
	}

	var session *http.Cookie
	for _, c := range callback.Cookies() {
		if c.Name == sessionCookieName {
			session = c
		}
	}
	if session == nil {
		t.Fatalf("the callback did not set the %s cookie", sessionCookieName)
	}
	if !session.Secure {
		t.Error("session cookie must be Secure: never sent over plain HTTP")
	}
	if session.Domain != "" {
		t.Errorf("Domain = %q, want none: the cookie stays on the API host", session.Domain)
	}
	if !session.HttpOnly {
		t.Error("session cookie must be HttpOnly")
	}
	if session.SameSite != http.SameSiteLaxMode {
		t.Errorf("SameSite = %v, want Lax", session.SameSite)
	}
	if session.Path != "/" {
		t.Errorf("Path = %q, want /", session.Path)
	}
}

func TestLocalDevelopmentWorksOverPlainHTTP(t *testing.T) {
	h := newHarness(t, inLocalDevelopment())

	landed := h.login(t)

	if landed.String() != h.frontend.URL+"/h" {
		t.Fatalf("landed on %s, want the post-login page without error", landed)
	}
	if status, who := h.me(t); status != http.StatusOK || who != h.idp.user {
		t.Errorf("GET /auth/me = %d %+v, want 200 %+v", status, who, h.idp.user)
	}
	if c := h.sessionCookie(); c == nil || c.Name != "session" {
		t.Errorf("session cookie = %v, want a cookie named session", c)
	}
}

func TestEveryLoginStartsAFreshSession(t *testing.T) {
	h := newHarness(t)
	// A value planted before login (session fixation) must not be adopted.
	h.setSessionCookie("planted-by-an-attacker")

	h.login(t)
	first := h.sessionCookie()
	h.login(t)
	second := h.sessionCookie()

	if first == nil || second == nil {
		t.Fatal("login did not set a session cookie")
	}
	if first.Value == "planted-by-an-attacker" {
		t.Error("login kept the session identifier planted before it")
	}
	if first.Value == second.Value {
		t.Error("two logins share the same session identifier")
	}
}

func TestLoginCancelledAtTheIdPOpensNoSession(t *testing.T) {
	h := newHarness(t)
	h.idp.set(func(p *fakeIdP) { p.authorizeError = "access_denied" })

	landed := h.login(t)

	if !landedWithError(landed) {
		t.Errorf("landed on %s, want the post-login page with auth_error=1", landed)
	}
	if strings.Contains(landed.String(), "internal") {
		t.Errorf("redirect %s leaks the IdP error description", landed)
	}
	if status, _ := h.me(t); status != http.StatusUnauthorized {
		t.Errorf("GET /auth/me = %d, want 401", status)
	}
}

func TestCallbackWithForgedStateIsRejectedBeforeAnyCodeExchange(t *testing.T) {
	h := newHarness(t)

	// An attacker sends the victim to the callback with their own code.
	resp, err := h.browser.Get(h.api.URL + "/auth/callback?code=attacker-code&state=forged")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if !landedWithError(resp.Request.URL) {
		t.Errorf("landed on %s, want the post-login page with auth_error=1", resp.Request.URL)
	}
	if n := h.idp.tokenRequestCount(); n != 0 {
		t.Errorf("the code was sent to the IdP %d time(s), want 0", n)
	}
	if status, _ := h.me(t); status != http.StatusUnauthorized {
		t.Errorf("GET /auth/me = %d, want 401", status)
	}
}

func TestIDTokenNotSignedByTheIdPIsRejected(t *testing.T) {
	h := newHarness(t)
	other := newFakeIdP(t).key
	h.idp.set(func(p *fakeIdP) { p.signWith = other })

	landed := h.login(t)

	if !landedWithError(landed) {
		t.Errorf("landed on %s, want auth_error=1", landed)
	}
	if status, _ := h.me(t); status != http.StatusUnauthorized {
		t.Errorf("GET /auth/me = %d, want 401", status)
	}
}

func TestIDTokenIssuedForAnotherApplicationIsRejected(t *testing.T) {
	h := newHarness(t)
	h.idp.set(func(p *fakeIdP) { p.audience = "another-client" })

	landed := h.login(t)

	if !landedWithError(landed) {
		t.Errorf("landed on %s, want auth_error=1", landed)
	}
	if status, _ := h.me(t); status != http.StatusUnauthorized {
		t.Errorf("GET /auth/me = %d, want 401", status)
	}
}

func TestLoginFailsCleanlyWhenSessionsCannotBeStored(t *testing.T) {
	h := newHarness(t, withStore(failingStore{}))

	landed := h.login(t)

	if !landedWithError(landed) {
		t.Errorf("landed on %s, want auth_error=1", landed)
	}
	if h.sessionCookie() != nil {
		t.Error("a session cookie was set although no session was stored")
	}
	if !strings.Contains(h.logs.String(), `"level":"ERROR"`) {
		t.Error("the storage failure was not logged as an error")
	}
}

func TestMeRequiresAValidSession(t *testing.T) {
	cases := map[string]func(t *testing.T, h *harness){
		"no cookie": func(*testing.T, *harness) {},
		"unknown session": func(_ *testing.T, h *harness) {
			h.setSessionCookie("does-not-exist")
		},
		"expired session": func(t *testing.T, h *harness) {
			h.setSessionCookie(h.newSession(t, auth.Session{
				Actor:     actor.Actor{ID: "user-1"},
				ExpiresAt: time.Now().Add(-time.Minute),
			}))
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			arrange(t, h)
			if status, _ := h.me(t); status != http.StatusUnauthorized {
				t.Errorf("GET /auth/me = %d, want 401", status)
			}
		})
	}
}

func TestMeFailsClosedWhenTheSessionStoreIsDown(t *testing.T) {
	h := newHarness(t, withStore(failingStore{}))
	h.setSessionCookie("any-value")

	if status, _ := h.me(t); status != http.StatusUnauthorized {
		t.Errorf("GET /auth/me = %d, want 401", status)
	}
	if !strings.Contains(h.logs.String(), `"level":"ERROR"`) {
		t.Error("the storage failure was not logged as an error")
	}
}

// RP-initiated logout goes through the browser: only then does the IdP see
// its own session cookie and end the right session.
func TestLogoutEndsTheSessionHereAndAtTheIdP(t *testing.T) {
	h := newHarness(t)
	h.login(t)
	stolen := h.sessionCookie()

	resp, err := h.browser.Post(h.api.URL+"/auth/logout", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if landed := resp.Request.URL.String(); landed != h.frontend.URL+"/bye" {
		t.Errorf("landed on %s, want the post-logout page", landed)
	}
	reqs := h.idp.endSessionRequests()
	if len(reqs) != 1 {
		t.Fatalf("IdP received %d end session requests, want 1", len(reqs))
	}
	if !reqs[0].fromBrowser {
		t.Error("the end session request did not come from the browser: the IdP could not end its session")
	}
	params := reqs[0].params
	if params.Get("id_token_hint") == "" {
		t.Error("end session request carries no id_token_hint")
	}
	if got := params.Get("client_id"); got != testClientID {
		t.Errorf("client_id = %q, want %q", got, testClientID)
	}
	if got := params.Get("post_logout_redirect_uri"); got != h.frontend.URL+"/bye" {
		t.Errorf("post_logout_redirect_uri = %q, want the post-logout page", got)
	}
	if status, _ := h.me(t); status != http.StatusUnauthorized {
		t.Errorf("GET /auth/me = %d after logout, want 401", status)
	}
	// The session is gone server-side: replaying the old cookie fails.
	h.setSessionCookie(stolen.Value)
	if status, _ := h.me(t); status != http.StatusUnauthorized {
		t.Errorf("GET /auth/me with the old cookie = %d, want 401", status)
	}
}

// The local session is closed before the browser leaves for the IdP: a user
// who never reaches it (IdP down, tab closed) is still logged out here.
func TestLocalSessionIsClosedBeforeLeavingForTheIdP(t *testing.T) {
	h := newHarness(t)
	h.login(t)
	stolen := h.sessionCookie()

	resp, err := h.noRedirect().Post(h.api.URL+"/auth/logout", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, h.idp.issuer()+"/end_session?") {
		t.Errorf("redirected to %q, want the IdP end session endpoint", loc)
	}
	h.setSessionCookie(stolen.Value)
	if status, _ := h.me(t); status != http.StatusUnauthorized {
		t.Errorf("GET /auth/me = %d before reaching the IdP, want 401", status)
	}
}

// RP-initiated logout is optional in OIDC: without it, logging out is a
// normal case that goes straight to the post-logout page.
func TestLogoutWithoutEndSessionEndpointGoesToThePostLogoutPage(t *testing.T) {
	h := newHarness(t, withoutEndSession())
	h.login(t)

	resp, err := h.noRedirect().Post(h.api.URL+"/auth/logout", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if loc := resp.Header.Get("Location"); loc != h.frontend.URL+"/bye" {
		t.Errorf("redirected to %q, want the post-logout page", loc)
	}
	// Checked before /auth/me, whose 401 is logged as a warning.
	if logs := h.logs.String(); strings.Contains(logs, `"level":"WARN"`) || strings.Contains(logs, `"level":"ERROR"`) {
		t.Errorf("a normal logout logged a warning or an error:\n%s", logs)
	}
	if status, _ := h.me(t); status != http.StatusUnauthorized {
		t.Errorf("GET /auth/me = %d after logout, want 401", status)
	}
}

func TestLogoutWithoutSessionClearsTheCookieAndRedirects(t *testing.T) {
	h := newHarness(t)
	h.setSessionCookie("does-not-exist")

	resp, err := h.noRedirect().Post(h.api.URL+"/auth/logout", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != h.frontend.URL+"/bye" {
		t.Errorf("redirected to %q, want the post-logout page", loc)
	}
	if h.sessionCookie() != nil {
		t.Error("the session cookie was not cleared")
	}
	if n := len(h.idp.endSessionRequests()); n != 0 {
		t.Errorf("IdP received %d end session requests, want 0", n)
	}
}

// --- Audit -----------------------------------------------------------------

func TestLoginIsAudited(t *testing.T) {
	h := newHarness(t)
	before := time.Now()

	h.login(t)

	events := h.audit.events()
	if len(events) != 1 {
		t.Fatalf("got %d audit events, want 1: %+v", len(events), events)
	}
	e := events[0]
	if e.Type != "auth.login" || e.ActorID != h.idp.user.Subject {
		t.Errorf("event = %s by %q, want auth.login by %q", e.Type, e.ActorID, h.idp.user.Subject)
	}
	if e.IP != "127.0.0.1" {
		t.Errorf("event IP = %q, want the client address 127.0.0.1", e.IP)
	}
	if e.RequestID == "" {
		t.Error("event has no request ID to correlate it with the logs")
	}
	if e.OccurredAt.Before(before) || e.OccurredAt.After(time.Now()) {
		t.Errorf("event time = %v, want during the login", e.OccurredAt)
	}
}

// userAgent sends ua with every request of a browser.
type userAgent struct {
	ua   string
	next http.RoundTripper
}

func (u userAgent) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("User-Agent", u.ua)
	return u.next.RoundTrip(r)
}

func TestLoginEventRecordsTheDevice(t *testing.T) {
	for name, tc := range map[string]struct{ sent, want string }{
		"browser":       {sent: "Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0", want: "Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0"},
		"too long":      {sent: strings.Repeat("a", 5000), want: strings.Repeat("a", 512)},
		"cut character": {sent: strings.Repeat("a", 511) + "\u00e9", want: strings.Repeat("a", 511)},
		"invalid bytes": {sent: "curl\xff/8", want: "curl/8"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.browser.Transport = userAgent{ua: tc.sent, next: h.browser.Transport}

			h.login(t)

			events := h.audit.events()
			if len(events) != 1 {
				t.Fatalf("got %d audit events, want 1", len(events))
			}
			if got := events[0].UserAgent; got != tc.want {
				t.Errorf("user agent = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLoginFailsWhenItCannotBeAudited(t *testing.T) {
	h := newHarness(t)
	h.audit.setDown(true)

	landed := h.login(t)

	// A login without its audit trace must not exist: no session either.
	if !landedWithError(landed) {
		t.Errorf("landed on %s, want auth_error=1", landed)
	}
	if h.sessionCookie() != nil {
		t.Error("a session cookie was set although the login was not audited")
	}
	if n := h.store.count(); n != 0 {
		t.Errorf("%d session(s) stored although the login was not audited", n)
	}
	if status, _ := h.me(t); status != http.StatusUnauthorized {
		t.Errorf("GET /auth/me = %d, want 401", status)
	}
	if !strings.Contains(h.logs.String(), `"level":"ERROR"`) {
		t.Error("the audit failure was not logged as an error")
	}
}

func TestLogoutIsAudited(t *testing.T) {
	h := newHarness(t)
	h.login(t)

	resp, err := h.noRedirect().Post(h.api.URL+"/auth/logout", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	events := h.audit.events()
	if len(events) != 2 || events[1].Type != "auth.logout" || events[1].ActorID != h.idp.user.Subject {
		t.Errorf("audit events = %+v, want auth.login then auth.logout by %q", events, h.idp.user.Subject)
	}
	if ua := events[len(events)-1].UserAgent; ua != "" {
		t.Errorf("logout user agent = %q, want none: the login already has it", ua)
	}
}

func TestLogoutIsNeverRecordedWithoutClosingTheSession(t *testing.T) {
	h := newHarness(t)
	h.login(t)
	cookie := h.sessionCookie()
	h.audit.setDown(true)

	resp, err := h.noRedirect().Post(h.api.URL+"/auth/logout", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	// No logout event, so the session was not closed either: both happen
	// together or not at all. The session ends at its expiry.
	for _, e := range h.audit.events() {
		if e.Type == "auth.logout" {
			t.Error("a logout was audited although it failed")
		}
	}
	h.setSessionCookie(cookie.Value)
	if status, _ := h.me(t); status != http.StatusOK {
		t.Errorf("GET /auth/me = %d, want the session still open", status)
	}
	if !strings.Contains(h.logs.String(), `"level":"ERROR"`) {
		t.Error("the failed logout was not logged as an error")
	}
}

func TestFailedLoginsAreNotAudited(t *testing.T) {
	h := newHarness(t)
	h.idp.set(func(p *fakeIdP) { p.authorizeError = "access_denied" })
	h.login(t)
	resp, err := h.browser.Get(h.api.URL + "/auth/callback?code=attacker-code&state=forged")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	// Failures go to the logs: anyone could fill an immutable audit trail.
	if events := h.audit.events(); len(events) != 0 {
		t.Errorf("audit events = %+v, want none", events)
	}
}

func TestLogoutWithoutSessionIsNotAudited(t *testing.T) {
	h := newHarness(t)
	h.setSessionCookie("does-not-exist")

	resp, err := h.noRedirect().Post(h.api.URL+"/auth/logout", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if events := h.audit.events(); len(events) != 0 {
		t.Errorf("audit events = %+v, want none", events)
	}
}
