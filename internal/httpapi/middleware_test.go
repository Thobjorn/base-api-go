package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"regexp"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"api/internal/httpapi"
)

// stubAuth stands for the authenticator. Its handlers simulate the
// application behind the middlewares: a handler that panics, one that reads
// the request body.
type stubAuth struct{}

// Login simulates a faulty handler.
func (stubAuth) Login() http.Handler {
	return http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("database password is hunter2")
	})
}

func (stubAuth) Callback() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusFound)
	})
}

// Logout simulates a handler reading the request body.
func (stubAuth) Logout() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusSeeOther)
	})
}

func (stubAuth) Me() http.Handler { return http.NotFoundHandler() }
func (stubAuth) RequireSession(next http.Handler) http.Handler {
	return next
}

func (stubAuth) Interceptor() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc { return next }
}

// api is the router as deployed, with the access log captured.
type api struct {
	handler http.Handler
	logs    *bytes.Buffer
}

type apiOption func(*httpapi.Deps)

func withOrigins(origins ...string) apiOption {
	return func(d *httpapi.Deps) { d.CORSAllowedOrigins = origins }
}

func withTrustedProxies(prefixes ...string) apiOption {
	return func(d *httpapi.Deps) {
		for _, p := range prefixes {
			d.TrustedProxies = append(d.TrustedProxies, netip.MustParsePrefix(p))
		}
	}
}

func withDatabase(db httpapi.Pinger) apiOption {
	return func(d *httpapi.Deps) { d.DB = db }
}

func newAPI(opts ...apiOption) *api {
	logs := &bytes.Buffer{}
	deps := httpapi.Deps{
		Logger:       slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Auth:         stubAuth{},
		DB:           healthyDB{},
		MaxBodyBytes: 1024,
	}
	for _, opt := range opts {
		opt(&deps)
	}
	return &api{handler: httpapi.NewRouter(deps), logs: logs}
}

func (a *api) do(req *http.Request) *http.Response {
	rec := httptest.NewRecorder()
	a.handler.ServeHTTP(rec, req)
	return rec.Result()
}

func (a *api) get(path string) *http.Response {
	return a.do(httptest.NewRequest(http.MethodGet, path, nil))
}

// accessLogs returns the access log entries.
func (a *api) accessLogs(t *testing.T) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(a.logs.String()), "\n") {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		if e["msg"] == "http request" {
			entries = append(entries, e)
		}
	}
	return entries
}

// --- Request ID ------------------------------------------------------------

var generatedID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func TestEveryResponseCarriesARequestID(t *testing.T) {
	a := newAPI()

	for _, path := range []string{"/healthz", "/does-not-exist"} {
		if id := a.get(path).Header.Get("X-Request-ID"); !generatedID.MatchString(id) {
			t.Errorf("%s: X-Request-ID = %q, want a generated identifier", path, id)
		}
	}
}

func TestRequestIDFromTheCallerIsKept(t *testing.T) {
	a := newAPI()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("X-Request-ID", "gateway-7f3a.42_b")

	if id := a.do(req).Header.Get("X-Request-ID"); id != "gateway-7f3a.42_b" {
		t.Errorf("X-Request-ID = %q, want the caller's identifier", id)
	}
}

func TestUnsafeRequestIDFromTheCallerIsReplaced(t *testing.T) {
	for name, id := range map[string]string{
		"log injection": "abc\nlevel=ERROR msg=forged",
		"spaces":        "abc def",
		"too long":      strings.Repeat("a", 129),
		"markup":        "<script>",
	} {
		t.Run(name, func(t *testing.T) {
			a := newAPI()
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			req.Header.Set("X-Request-ID", id)

			if got := a.do(req).Header.Get("X-Request-ID"); !generatedID.MatchString(got) {
				t.Errorf("X-Request-ID = %q, want a generated identifier", got)
			}
		})
	}
}

// --- Access log ------------------------------------------------------------

func TestEveryRequestIsLoggedOnce(t *testing.T) {
	a := newAPI()

	resp := a.get("/healthz")

	entries := a.accessLogs(t)
	if len(entries) != 1 {
		t.Fatalf("got %d access log entries, want 1", len(entries))
	}
	e := entries[0]
	want := map[string]any{
		"method":     "GET",
		"path":       "/healthz",
		"route":      "GET /healthz",
		"status":     float64(http.StatusOK),
		"request_id": resp.Header.Get("X-Request-ID"),
	}
	for k, v := range want {
		if e[k] != v {
			t.Errorf("access log %s = %v, want %v", k, e[k], v)
		}
	}
}

func TestAccessLogLevelFollowsTheOutcome(t *testing.T) {
	cases := map[string]struct {
		path  string
		level string
	}{
		"success":      {"/healthz", "INFO"},
		"client error": {"/does-not-exist", "WARN"},
		"server error": {"/auth/login", "ERROR"}, // the handler panics
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			a := newAPI()
			a.get(tc.path)

			entries := a.accessLogs(t)
			if len(entries) != 1 || entries[0]["level"] != tc.level {
				t.Errorf("access log = %v, want one entry at %s", entries, tc.level)
			}
		})
	}
}

func TestQueryStringsNeverReachTheLogs(t *testing.T) {
	a := newAPI()

	// The OIDC callback carries the authorization code in the query string.
	a.get("/auth/callback?code=authorization-code-secret&state=state-secret")

	if strings.Contains(a.logs.String(), "secret") {
		t.Errorf("logs contain the query string: %s", a.logs.String())
	}
}

// --- Panics ----------------------------------------------------------------

func TestPanicBecomesAGeneric500AndTheServerKeepsServing(t *testing.T) {
	a := newAPI()

	resp := a.get("/auth/login")
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", resp.StatusCode)
	}
	if strings.Contains(string(body), "hunter2") {
		t.Errorf("response %q reveals the panic value", body)
	}
	if !strings.Contains(a.logs.String(), "panic recovered") || !strings.Contains(a.logs.String(), "hunter2") {
		t.Error("the panic and its value were not logged for investigation")
	}
	if a.get("/healthz").StatusCode != http.StatusOK {
		t.Error("the router stopped serving after a panic")
	}
}

// --- Security headers --------------------------------------------------------

func TestEveryResponseCarriesSecurityHeaders(t *testing.T) {
	want := map[string]string{
		"X-Content-Type-Options":    "nosniff",
		"X-Frame-Options":           "DENY",
		"Referrer-Policy":           "no-referrer",
		"Content-Security-Policy":   "default-src 'none'; frame-ancestors 'none'",
		"Cache-Control":             "no-store",
		"Strict-Transport-Security": "max-age=31536000",
	}
	for _, path := range []string{"/healthz", "/does-not-exist", "/auth/login", "/auth/callback"} {
		t.Run(path, func(t *testing.T) {
			resp := newAPI().get(path)
			for name, value := range want {
				if got := resp.Header.Get(name); got != value {
					t.Errorf("%s = %q, want %q", name, got, value)
				}
			}
		})
	}
}

// --- Body size limit ---------------------------------------------------------

func TestRequestBodiesAreLimited(t *testing.T) {
	a := newAPI() // limit: 1024 bytes

	small := a.do(httptest.NewRequest(http.MethodPost, "/auth/logout", strings.NewReader(strings.Repeat("a", 1024))))
	large := a.do(httptest.NewRequest(http.MethodPost, "/auth/logout", strings.NewReader(strings.Repeat("a", 1025))))

	if small.StatusCode != http.StatusSeeOther {
		t.Errorf("body at the limit: status = %d, want it accepted", small.StatusCode)
	}
	if large.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("body over the limit: status = %d, want 413", large.StatusCode)
	}
}

// --- CORS --------------------------------------------------------------------

func preflight(a *api, origin, method string, headers ...string) *http.Response {
	req := httptest.NewRequest(http.MethodOptions, "/api/acme.users.v1.UserService/GetUser", nil)
	req.Header.Set("Origin", origin)
	req.Header.Set("Access-Control-Request-Method", method)
	if len(headers) > 0 {
		req.Header.Set("Access-Control-Request-Headers", strings.Join(headers, ", "))
	}
	return a.do(req)
}

func headerList(resp *http.Response, name string) []string {
	var out []string
	for _, v := range resp.Header.Values(name) {
		for _, item := range strings.Split(v, ",") {
			out = append(out, strings.ToLower(strings.TrimSpace(item)))
		}
	}
	return out
}

func contains(list []string, item string) bool {
	for _, v := range list {
		if v == strings.ToLower(item) {
			return true
		}
	}
	return false
}

func TestAllowedOriginCanSendTheSessionCookie(t *testing.T) {
	a := newAPI(withOrigins("https://app.example.com"))

	for _, resp := range []*http.Response{
		fromOrigin(a.handler, http.MethodGet, "https://app.example.com"),
		preflight(a, "https://app.example.com", http.MethodPost),
	} {
		if got := resp.Header.Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Errorf("Access-Control-Allow-Credentials = %q, want true", got)
		}
	}
}

func TestPreflightAllowsConnectCalls(t *testing.T) {
	a := newAPI(withOrigins("https://app.example.com"))

	resp := preflight(a, "https://app.example.com", http.MethodPost,
		"Content-Type", "Connect-Protocol-Version", "Connect-Timeout-Ms", "X-Request-ID")

	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("status = %d, want 204", resp.StatusCode)
	}
	if !contains(headerList(resp, "Access-Control-Allow-Methods"), http.MethodPost) {
		t.Errorf("Access-Control-Allow-Methods = %v, want POST", headerList(resp, "Access-Control-Allow-Methods"))
	}
	allowed := headerList(resp, "Access-Control-Allow-Headers")
	for _, h := range []string{"Content-Type", "Connect-Protocol-Version", "Connect-Timeout-Ms", "X-Request-ID"} {
		if !contains(allowed, h) {
			t.Errorf("Access-Control-Allow-Headers = %v, want %s", allowed, h)
		}
	}
	if resp.Header.Get("Access-Control-Max-Age") == "" {
		t.Error("preflight is not cacheable: no Access-Control-Max-Age")
	}
}

func TestBrowserCanReadTheRequestID(t *testing.T) {
	a := newAPI(withOrigins("https://app.example.com"))

	resp := fromOrigin(a.handler, http.MethodGet, "https://app.example.com")

	if !contains(headerList(resp, "Access-Control-Expose-Headers"), "X-Request-ID") {
		t.Errorf("Access-Control-Expose-Headers = %v, want X-Request-ID", headerList(resp, "Access-Control-Expose-Headers"))
	}
}

func TestCORSResponsesVaryByOrigin(t *testing.T) {
	a := newAPI(withOrigins("https://app.example.com"))

	// Without Vary: Origin, a cache could serve one origin's answer to another.
	resp := fromOrigin(a.handler, http.MethodGet, "https://app.example.com")

	if !contains(headerList(resp, "Vary"), "Origin") {
		t.Errorf("Vary = %v, want Origin", headerList(resp, "Vary"))
	}
}

func TestUnknownOriginGetsNoCORSPermission(t *testing.T) {
	a := newAPI(withOrigins("https://app.example.com"))

	for _, resp := range []*http.Response{
		fromOrigin(a.handler, http.MethodGet, "https://evil.example.com"),
		preflight(a, "https://evil.example.com", http.MethodPost),
	} {
		for _, h := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials", "Access-Control-Allow-Methods"} {
			if got := resp.Header.Get(h); got != "" {
				t.Errorf("%s = %q, want none", h, got)
			}
		}
	}
}

func TestCORSIsOffWithoutConfiguredOrigins(t *testing.T) {
	a := newAPI()

	resp := fromOrigin(a.handler, http.MethodGet, "https://app.example.com")

	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("Access-Control-Allow-Origin = %q, want none", got)
	}
}

// --- Probes ------------------------------------------------------------------

// failingPinger stands for an unreachable database.
type failingPinger struct{}

func (failingPinger) Ping(context.Context) error {
	return errors.New("dial tcp 10.0.0.12:5432: connection refused")
}

func TestLivenessDoesNotDependOnTheDatabase(t *testing.T) {
	a := newAPI(withDatabase(failingPinger{}))

	if status := a.get("/healthz").StatusCode; status != http.StatusOK {
		t.Errorf("GET /healthz = %d with the database down, want 200", status)
	}
}

func TestReadinessReportsTheDatabaseWithoutDetails(t *testing.T) {
	healthy := newAPI()
	if status := healthy.get("/readyz").StatusCode; status != http.StatusOK {
		t.Errorf("GET /readyz = %d with the database up, want 200", status)
	}

	down := newAPI(withDatabase(failingPinger{}))
	resp := down.get("/readyz")
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz = %d with the database down, want 503", resp.StatusCode)
	}
	if strings.Contains(string(body), "10.0.0.12") {
		t.Errorf("response %q reveals the database address", body)
	}
	if !strings.Contains(down.logs.String(), "10.0.0.12") {
		t.Error("the database error was not logged for investigation")
	}
}

// --- Client IP -----------------------------------------------------------------

// clientIPLogged sends a request from remoteAddr with the given
// X-Forwarded-For and returns the client IP recorded in the access log.
func clientIPLogged(t *testing.T, a *api, remoteAddr, forwardedFor string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.RemoteAddr = remoteAddr
	if forwardedFor != "" {
		req.Header.Set("X-Forwarded-For", forwardedFor)
	}
	a.do(req)
	entries := a.accessLogs(t)
	if len(entries) != 1 {
		t.Fatalf("got %d access log entries, want 1", len(entries))
	}
	ip, _ := entries[0]["client_ip"].(string)
	return ip
}

func TestForwardedForIsIgnoredWithoutTrustedProxies(t *testing.T) {
	a := newAPI()

	// Anyone can send this header: without trusted proxies it proves nothing.
	if ip := clientIPLogged(t, a, "198.51.100.7:51000", "203.0.113.9"); ip != "198.51.100.7" {
		t.Errorf("client IP = %q, want the connection address 198.51.100.7", ip)
	}
}

func TestClientIPComesFromTrustedProxies(t *testing.T) {
	a := newAPI(withTrustedProxies("10.0.0.0/8"))

	// The ingress (10.1.2.3) adds the address it received the request from.
	if ip := clientIPLogged(t, a, "10.1.2.3:443", "198.51.100.7"); ip != "198.51.100.7" {
		t.Errorf("client IP = %q, want 198.51.100.7", ip)
	}
}

func TestClientIPWalksBackThroughEveryTrustedProxy(t *testing.T) {
	a := newAPI(withTrustedProxies("10.0.0.0/8", "192.0.2.0/24"))

	// Load balancer (192.0.2.10) -> ingress (10.1.2.3) -> API.
	if ip := clientIPLogged(t, a, "10.1.2.3:443", "198.51.100.7, 192.0.2.10"); ip != "198.51.100.7" {
		t.Errorf("client IP = %q, want 198.51.100.7", ip)
	}
}

func TestForgedForwardedForBehindATrustedProxyIsIgnored(t *testing.T) {
	a := newAPI(withTrustedProxies("10.0.0.0/8"))

	// The client sent "X-Forwarded-For: 203.0.113.9" itself; the ingress
	// appended the real address. Only the hop the ingress saw counts.
	if ip := clientIPLogged(t, a, "10.1.2.3:443", "203.0.113.9, 198.51.100.7"); ip != "198.51.100.7" {
		t.Errorf("client IP = %q, want 198.51.100.7", ip)
	}
}

func TestRequestFromAnUntrustedAddressKeepsItsOwnAddress(t *testing.T) {
	a := newAPI(withTrustedProxies("10.0.0.0/8"))

	// A client reaching the API directly cannot choose its IP.
	if ip := clientIPLogged(t, a, "203.0.113.50:40000", "198.51.100.7"); ip != "203.0.113.50" {
		t.Errorf("client IP = %q, want 203.0.113.50", ip)
	}
}
