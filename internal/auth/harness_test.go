package auth_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"api/internal/auth"
	"api/internal/httpapi"
)

// sessionCookieName is the production cookie name: the __Host- prefix makes
// browsers require Secure, Path=/ and no Domain.
const sessionCookieName = "__Host-session"

// harness is the API as deployed in production: the real router and the
// real Authenticator over HTTPS with secure cookies, talking to a fake IdP,
// with a browser-like client.
type harness struct {
	idp      *fakeIdP
	api      *httptest.Server
	frontend *httptest.Server
	store    auth.SessionStore
	logs     *syncBuffer
	browser  *http.Client
}

type harnessSettings struct {
	store auth.SessionStore
	// local runs the API like on a development machine: plain HTTP and
	// cookies without Secure. The IdP stays on HTTPS.
	local bool
}

type harnessOption func(*harnessSettings)

func withStore(s auth.SessionStore) harnessOption {
	return func(hs *harnessSettings) { hs.store = s }
}

func inLocalDevelopment() harnessOption {
	return func(hs *harnessSettings) { hs.local = true }
}

func newHarness(t *testing.T, opts ...harnessOption) *harness {
	t.Helper()
	idp := newFakeIdP(t)

	settings := harnessSettings{store: auth.NewMemoryStore()}
	for _, opt := range opts {
		opt(&settings)
	}
	scheme := "https"
	if settings.local {
		scheme = "http"
	}

	// Stands for the frontend pages the API redirects to.
	frontend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(frontend.Close)

	// Listening first: the redirect URL registered at the IdP needs its
	// address. Started once the handler is set.
	api := httptest.NewUnstartedServer(nil)
	apiURL := scheme + "://" + api.Listener.Addr().String()

	cfg := auth.Config{
		Issuer:           idp.issuer(),
		ClientID:         testClientID,
		ClientSecret:     testClientSecret,
		RedirectURL:      apiURL + "/auth/callback",
		Scopes:           []string{"openid", "profile", "email"},
		CookieHashKey:    randomBytes(t, 32),
		CookieEncryptKey: randomBytes(t, 32),
		SecureCookies:    !settings.local,
		SessionTTL:       time.Hour,
		PostLoginURL:     frontend.URL + "/h",
		PostLogoutURL:    frontend.URL + "/bye",
		// Trusts the test certificate of the fake IdP.
		HTTPClient: idp.srv.Client(),
	}
	store := settings.store

	logs := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	authenticator, err := auth.New(context.Background(), cfg, store, logger)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	api.Config.Handler = httpapi.NewRouter(httpapi.Deps{
		Logger:       logger,
		Auth:         authenticator,
		DB:           healthyDB{},
		MaxBodyBytes: 1 << 20,
	})
	if settings.local {
		api.Start()
	} else {
		api.StartTLS()
	}
	t.Cleanup(api.Close)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &harness{
		idp:      idp,
		api:      api,
		frontend: frontend,
		store:    store,
		logs:     logs,
		// All httptest TLS servers share one test certificate: this client
		// trusts the API, the IdP and the frontend.
		browser: &http.Client{Jar: jar, Transport: frontend.Client().Transport, Timeout: 10 * time.Second},
	}
}

// login runs the whole browser flow and returns the frontend URL the user
// lands on.
func (h *harness) login(t *testing.T) *url.URL {
	t.Helper()
	resp, err := h.browser.Get(h.api.URL + "/auth/login")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	return resp.Request.URL
}

func (h *harness) sessionCookie() *http.Cookie {
	u, _ := url.Parse(h.api.URL)
	for _, c := range h.browser.Jar.Cookies(u) {
		if c.Name == h.cookieName() {
			return c
		}
	}
	return nil
}

func (h *harness) setSessionCookie(value string) {
	u, _ := url.Parse(h.api.URL)
	h.browser.Jar.SetCookies(u, []*http.Cookie{{
		Name: h.cookieName(), Value: value, Path: "/", Secure: u.Scheme == "https",
	}})
}

func (h *harness) cookieName() string {
	if strings.HasPrefix(h.api.URL, "http://") {
		return "session"
	}
	return sessionCookieName
}

// newSession opens a session directly in the store, for tests that are not
// about the login flow.
func (h *harness) newSession(t *testing.T, s auth.Session) string {
	t.Helper()
	id, err := h.store.Create(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// noRedirect returns a client sharing the browser cookies that stops at the
// first response, to inspect redirects and Set-Cookie headers.
func (h *harness) noRedirect() *http.Client {
	return &http.Client{
		Jar:       h.browser.Jar,
		Transport: h.browser.Transport,
		Timeout:   h.browser.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func landedWithError(u *url.URL) bool { return u.Query().Get("auth_error") == "1" }

type healthyDB struct{}

func (healthyDB) Ping(context.Context) error { return nil }

// failingStore stands for an unreachable session database.
type failingStore struct{}

var errStoreDown = errors.New("session database unreachable")

func (failingStore) Create(context.Context, auth.Session) (string, error) { return "", errStoreDown }
func (failingStore) Get(context.Context, string) (auth.Session, bool, error) {
	return auth.Session{}, false, errStoreDown
}
func (failingStore) Delete(context.Context, string) error { return errStoreDown }

// syncBuffer collects logs written from server goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
