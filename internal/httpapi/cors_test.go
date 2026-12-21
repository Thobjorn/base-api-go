package httpapi_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect/v2"

	"api/internal/httpapi"
)

// noAuth stands for the authenticator: CORS does not depend on it.
type noAuth struct{}

func (noAuth) Login() http.Handler    { return http.NotFoundHandler() }
func (noAuth) Callback() http.Handler { return http.NotFoundHandler() }
func (noAuth) Logout() http.Handler   { return http.NotFoundHandler() }
func (noAuth) Me() http.Handler       { return http.NotFoundHandler() }
func (noAuth) RequireSession(next http.Handler) http.Handler {
	return next
}

func (noAuth) Interceptor() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc { return next }
}

type healthyDB struct{}

func (healthyDB) Ping(context.Context) error { return nil }

func router(origins ...string) http.Handler {
	return httpapi.NewRouter(httpapi.Deps{
		Logger:             slog.New(slog.DiscardHandler),
		Auth:               noAuth{},
		DB:                 healthyDB{},
		MaxBodyBytes:       1 << 20,
		CORSAllowedOrigins: origins,
	})
}

func fromOrigin(h http.Handler, method, origin string) *http.Response {
	req := httptest.NewRequest(method, "/healthz", nil)
	req.Header.Set("Origin", origin)
	if method == http.MethodOptions {
		req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Result()
}

func TestAnyOriginIsReflectedWhenWildcardIsConfigured(t *testing.T) {
	h := router("*")

	for _, method := range []string{http.MethodGet, http.MethodOptions} {
		resp := fromOrigin(h, method, "http://localhost:5173")
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "http://localhost:5173" {
			t.Errorf("%s: Access-Control-Allow-Origin = %q, want the request origin", method, got)
		}
	}
}

func TestOnlyConfiguredOriginsAreAllowed(t *testing.T) {
	h := router("https://app.example.com")

	if got := fromOrigin(h, http.MethodGet, "https://app.example.com").Header.Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Errorf("allowed origin: Access-Control-Allow-Origin = %q", got)
	}
	if got := fromOrigin(h, http.MethodGet, "https://evil.example.com").Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("other origin: Access-Control-Allow-Origin = %q, want none", got)
	}
}
