// Package httpapi is the inbound HTTP adapter: it mounts the Connect
// services generated from the Protobuf contracts and the authentication
// routes, and translates domain errors into Connect errors.
package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
)

// BasePath prefixes Connect procedures. The version is carried by the
// proto packages (e.g. acme.users.v1), hence no /v1 here.
const BasePath = "/api"

// Pinger is implemented by *pgxpool.Pool; used by the readiness probe.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Authenticator is implemented by *auth.Authenticator. It is declared here,
// on the consumer side, so it can be replaced by a fake in tests.
type Authenticator interface {
	Login() http.Handler
	Callback() http.Handler
	Logout() http.Handler
	Me() http.Handler
	// RequireSession protects plain HTTP handlers registered on the mux.
	RequireSession(next http.Handler) http.Handler
	// Interceptor protects Connect procedures.
	Interceptor() connect.ServerInterceptor
}

// Deps lists the dependencies of the HTTP layer (injected by internal/app).
type Deps struct {
	Logger             *slog.Logger
	Auth               Authenticator
	DB                 Pinger
	MaxBodyBytes       int64
	CORSAllowedOrigins []string
	// TrustedProxies are the proxies (ingress, load balancer) whose
	// X-Forwarded-For header gives the client address. None by default.
	TrustedProxies []netip.Prefix
}

// NewRouter assembles the probes, authentication, Connect services and the
// middleware chain.
//
// Access is denied by default everywhere: plain HTTP routes require a
// session unless registered with Public, and Connect procedures require one
// unless listed in auth.Config.PublicProcedures.
func NewRouter(d Deps) http.Handler {
	mux := http.NewServeMux()
	rt := routes{mux: mux, auth: d.Auth}

	// Infrastructure probes (outside the business contract).
	rt.Public("GET /healthz", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rt.Public("GET /readyz", readiness(d.DB, d.Logger))

	// Authentication flow: browser navigations (redirects), outside BasePath.
	// Logout is public: it must work even with an expired session.
	rt.Public("GET /auth/login", d.Auth.Login())
	rt.Public("GET /auth/callback", d.Auth.Callback())
	rt.Public("POST /auth/logout", d.Auth.Logout())

	// Protected routes.
	rt.Handle("GET /auth/me", d.Auth.Me())

	// Business services generated from the contracts. The first interceptor
	// is the outermost: ErrorInterceptor also sees authentication rejections.
	server := connect.NewServer(
		ErrorInterceptor(d.Logger),
		d.Auth.Interceptor(),
	)
	// Register the services here, e.g.:
	// usersv1connect.RegisterUserServiceHandler(server, NewUserServer(d.Users))

	// Connect procedures are protected by the interceptor, not by routes.
	// Requiring the Connect-Protocol-Version header forces a CORS preflight
	// on every cross-origin call: CSRF protection for unary calls
	// authenticated by cookie.
	connecthttp.Mount(prefixedMux{mux: mux, prefix: BasePath}, server,
		connecthttp.WithRequireConnectProtocolHeader(),
	)

	// Order: the first middleware is the outermost.
	// No middleware below accessLog may clone the request (r.WithContext),
	// otherwise r.Pattern set by the mux would not be visible in the logs.
	return chain(mux,
		requestID,
		clientIP(d.TrustedProxies),
		accessLog(d.Logger),
		recoverer(d.Logger),
		securityHeaders,
		cors(d.CORSAllowedOrigins),
		maxBody(d.MaxBodyBytes),
	)
}

// routes registers the plain HTTP handlers. Every route requires a session
// unless it is explicitly declared public: forgetting to protect a route
// fails closed. Protection is applied per route, after the mux, so the
// request is cloned only once r.Pattern is set for the access log.
type routes struct {
	mux  *http.ServeMux
	auth Authenticator
}

// Handle registers a handler that requires a session.
func (rt routes) Handle(pattern string, h http.Handler) {
	rt.mux.Handle(pattern, rt.auth.RequireSession(h))
}

// Public registers a handler reachable without a session.
func (rt routes) Public(pattern string, h http.Handler) {
	rt.mux.Handle(pattern, h)
}

// prefixedMux registers Connect procedures under BasePath. Unlike
// http.StripPrefix, it does not clone the request: r.Pattern stays visible
// in the access log, with one entry per procedure.
type prefixedMux struct {
	mux    *http.ServeMux
	prefix string
}

func (p prefixedMux) Handle(pattern string, h http.Handler) {
	p.mux.Handle(p.prefix+pattern, h)
}

func readiness(db Pinger, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := db.Ping(ctx); err != nil {
			logger.WarnContext(ctx, "readiness check failed", slog.Any("error", err))
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}
