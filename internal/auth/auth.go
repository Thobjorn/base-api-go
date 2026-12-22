// Package auth is the authentication adapter: server-side OIDC flow
// (code + PKCE + client secret), sessions and actor resolution.
// The domain never depends on it: it only knows actor.Actor.
package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/zitadel/oidc/v3/pkg/client/rp"
	httphelper "github.com/zitadel/oidc/v3/pkg/http"
	"github.com/zitadel/oidc/v3/pkg/oidc"

	"api/internal/actor"
)

// Config holds the OIDC and session settings.
type Config struct {
	Issuer       string // IdP URL
	ClientID     string
	ClientSecret string
	RedirectURL  string   // public URL of /auth/callback, registered identically at the IdP
	Scopes       []string // e.g. openid profile email offline_access

	// Keys for the short-lived cookies (state, PKCE verifier): 32 bytes each.
	CookieHashKey    []byte
	CookieEncryptKey []byte

	SecureCookies bool // false only for local development without HTTPS
	SessionTTL    time.Duration
	PostLoginURL  string // frontend page after login
	PostLogoutURL string // frontend page after logout, registered at the IdP

	// PublicProcedures lists the Connect procedures reachable without a
	// session (e.g. "/acme.users.v1.UserService/GetPublicProfile").
	// Everything else requires a session: deny by default.
	PublicProcedures []string

	// HTTPClient is used for every call to the IdP (discovery, keys, code
	// exchange, logout): set it for timeouts, a proxy or a private CA.
	// Nil means the oidc library default.
	HTTPClient *http.Client
}

// Authenticator handles login, callback, logout and actor resolution for
// Connect services.
type Authenticator struct {
	cfg        Config
	rp         rp.RelyingParty
	store      SessionStore
	tx         Transaction
	logger     *slog.Logger
	public     map[string]struct{}
	cookieName string
}

// New queries the IdP's OIDC discovery endpoint: the application does not
// start if the IdP is unreachable. store reads sessions; tx writes them
// together with their audit events. The oidc library logs through the global
// slog default, set in main.
func New(ctx context.Context, cfg Config, store SessionStore, tx Transaction, logger *slog.Logger) (*Authenticator, error) {
	a := &Authenticator{
		cfg:        cfg,
		store:      store,
		tx:         tx,
		logger:     logger,
		public:     make(map[string]struct{}, len(cfg.PublicProcedures)),
		cookieName: "session",
	}
	for _, p := range cfg.PublicProcedures {
		a.public[p] = struct{}{}
	}
	if cfg.SecureCookies {
		// The __Host- prefix enforces Secure, Path=/ and no Domain.
		a.cookieName = "__Host-session"
	}

	cookieOpts := []httphelper.CookieHandlerOpt{httphelper.WithSameSite(http.SameSiteLaxMode)}
	if !cfg.SecureCookies {
		cookieOpts = append(cookieOpts, httphelper.WithUnsecure())
	}
	cookies := httphelper.NewCookieHandler(cfg.CookieHashKey, cfg.CookieEncryptKey, cookieOpts...)

	rpOpts := []rp.Option{
		rp.WithCookieHandler(cookies),
		rp.WithPKCE(cookies),
		rp.WithSigningAlgsFromDiscovery(),
		rp.WithErrorHandler(a.onIdPError),
		rp.WithUnauthorizedHandler(a.onUnauthorized),
	}
	if cfg.HTTPClient != nil {
		rpOpts = append(rpOpts, rp.WithHTTPClient(cfg.HTTPClient))
	}
	relyingParty, err := rp.NewRelyingPartyOIDC(ctx,
		cfg.Issuer, cfg.ClientID, cfg.ClientSecret, cfg.RedirectURL, cfg.Scopes, rpOpts...)
	if err != nil {
		return nil, fmt.Errorf("auth: oidc discovery: %w", err)
	}
	a.rp = relyingParty
	return a, nil
}

// Login redirects to the IdP after storing the state and the PKCE verifier
// in encrypted cookies.
func (a *Authenticator) Login() http.Handler {
	return rp.AuthURLHandler(randomToken, a.rp)
}

// Callback checks the state, exchanges the code (server to server, with the
// verifier and the client secret), verifies the ID token, reads the profile
// from userinfo and opens the session.
//
// The ID token proves who signed in (sub); the profile comes from userinfo,
// the reference source: OIDC does not require providers to put it in the ID
// token. The userinfo sub must match the ID token's, otherwise the login is
// refused, as it is when userinfo fails: no session with a partial profile.
func (a *Authenticator) Callback() http.Handler {
	return rp.CodeExchangeHandler(rp.UserinfoCallback(a.onTokens), a.rp)
}

func (a *Authenticator) onTokens(w http.ResponseWriter, r *http.Request, tokens *oidc.Tokens[*oidc.IDTokenClaims], _ string, _ rp.RelyingParty, info *oidc.UserInfo) {
	s := Session{
		Actor:        actor.Actor{ID: tokens.IDTokenClaims.Subject, Email: info.Email, Name: info.Name},
		IDToken:      tokens.IDToken,
		AccessToken:  tokens.AccessToken,
		RefreshToken: tokens.RefreshToken,
		ExpiresAt:    time.Now().Add(a.cfg.SessionTTL),
	}
	// The session and its audit event are committed together: a login
	// never exists without both. A new identifier on every login: no
	// session fixation.
	var id string
	err := a.tx(r.Context(), func(sessions SessionStore, log AuditLog) error {
		var err error
		if id, err = sessions.Create(r.Context(), s); err != nil {
			return fmt.Errorf("create session: %w", err)
		}
		if err := log.Record(r.Context(), newEvent(r, EventLogin, s.Actor.ID)); err != nil {
			return fmt.Errorf("audit login: %w", err)
		}
		return nil
	})
	if err != nil {
		a.logger.ErrorContext(r.Context(), "login failed", slog.Any("error", err))
		a.redirectWithError(w, r)
		return
	}
	http.SetCookie(w, a.sessionCookie(id, int(a.cfg.SessionTTL.Seconds())))
	http.Redirect(w, r, a.cfg.PostLoginURL, http.StatusFound)
}

// Logout closes the local session, then sends the browser to the IdP's end
// session endpoint (OIDC RP-Initiated Logout) so that the IdP sees its own
// session cookie and ends it, and comes back to PostLogoutURL. Without that
// endpoint (it is optional in OIDC), the browser goes to PostLogoutURL.
// Must be called through a navigation (form POST), not fetch.
func (a *Authenticator) Logout() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := a.cfg.PostLogoutURL
		if c, err := r.Cookie(a.cookieName); err == nil {
			s, found, err := a.store.Get(r.Context(), c.Value)
			if err != nil {
				a.logger.ErrorContext(r.Context(), "session lookup failed", slog.Any("error", err))
			}
			if found {
				// Closed first: a browser that never reaches the IdP is
				// still logged out here.
				a.closeSession(r, c.Value, s.Actor.ID)
				if u, ok := a.endSessionURL(s.IDToken); ok {
					target = u
				}
			}
		}
		http.SetCookie(w, a.sessionCookie("", -1))
		http.Redirect(w, r, target, http.StatusSeeOther)
	})
}

// endSessionURL builds the RP-Initiated Logout request to the IdP, or
// reports false when the IdP publishes no end session endpoint.
func (a *Authenticator) endSessionURL(idToken string) (string, bool) {
	endpoint := a.rp.GetEndSessionEndpoint()
	if endpoint == "" {
		return "", false
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		a.logger.Error("invalid end session endpoint in the IdP discovery", slog.String("endpoint", endpoint))
		return "", false
	}
	q := u.Query()
	q.Set("id_token_hint", idToken)
	q.Set("client_id", a.cfg.ClientID)
	q.Set("post_logout_redirect_uri", a.cfg.PostLogoutURL)
	u.RawQuery = q.Encode()
	return u.String(), true
}

// closeSession deletes the session and records the logout together. On
// failure neither happens: the session ends at its expiry, and the error is
// logged. The browser cookie is cleared anyway.
func (a *Authenticator) closeSession(r *http.Request, id, actorID string) {
	err := a.tx(r.Context(), func(sessions SessionStore, log AuditLog) error {
		if err := sessions.Delete(r.Context(), id); err != nil {
			return fmt.Errorf("delete session: %w", err)
		}
		if err := log.Record(r.Context(), newEvent(r, EventLogout, actorID)); err != nil {
			return fmt.Errorf("audit logout: %w", err)
		}
		return nil
	})
	if err != nil {
		a.logger.ErrorContext(r.Context(), "logout failed", slog.Any("error", err))
	}
}

// Interceptor puts the actor in the context of Connect calls and rejects
// non-public procedures without a valid session.
func (a *Authenticator) Interceptor() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if act, ok := a.actorFromCall(ctx); ok {
				ctx = actor.WithActor(ctx, act)
			} else if _, public := a.public[spec.Procedure]; !public {
				return connect.NewError(connect.CodeUnauthenticated, "authentication required")
			}
			return next(ctx, spec, stream)
		}
	}
}

// RequireSession is the plain HTTP counterpart of Interceptor, for handlers
// registered directly on the mux: it puts the actor in the request context,
// or answers 401. Wrap only the handlers that need it, after the mux, so the
// request is cloned once r.Pattern is already set for the access log.
func (a *Authenticator) RequireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		act, ok := a.actorFromHeader(r.Context(), r.Header)
		if !ok {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(actor.WithActor(r.Context(), act)))
	})
}

// Me returns the current actor as JSON. Register it as a protected route:
// it relies on RequireSession to put the actor in the context, and answers
// 401 if there is none (e.g. if it were registered as public by mistake).
func (a *Authenticator) Me() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		act, ok := actor.FromContext(r.Context())
		if !ok {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			ID    string `json:"id"`
			Email string `json:"email"`
			Name  string `json:"name"`
		}{ID: act.ID, Email: act.Email, Name: act.Name})
	})
}

func (a *Authenticator) actorFromCall(ctx context.Context) (actor.Actor, bool) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return actor.Actor{}, false
	}
	return a.actorFromHeader(ctx, http.Header{"Cookie": info.RequestHeader().Values("Cookie")})
}

// actorFromHeader resolves the session cookie into an actor. It is the only
// place where a session is read, for both Connect calls and plain HTTP.
func (a *Authenticator) actorFromHeader(ctx context.Context, h http.Header) (actor.Actor, bool) {
	// Parse cookies with net/http, which skips malformed entries.
	req := http.Request{Header: h}
	c, err := req.Cookie(a.cookieName)
	if err != nil {
		return actor.Actor{}, false
	}
	s, found, err := a.store.Get(ctx, c.Value)
	if err != nil {
		a.logger.ErrorContext(ctx, "session lookup failed", slog.Any("error", err))
		return actor.Actor{}, false
	}
	if !found {
		return actor.Actor{}, false
	}
	return s.Actor, true
}

func (a *Authenticator) sessionCookie(value string, maxAge int) *http.Cookie {
	//nolint:gosec // G124: Secure follows AUTH_SECURE_COOKIES, which config forces to true outside development.
	return &http.Cookie{
		Name:     a.cookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   a.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
	}
}

// onIdPError handles errors returned by the IdP (user canceled, access
// denied...). onUnauthorized handles flow failures (invalid state, rejected
// code exchange...). By default, the library would send the error details to
// the browser: log them and redirect instead.
func (a *Authenticator) onIdPError(w http.ResponseWriter, r *http.Request, errorType, errorDesc, _ string) {
	a.logger.WarnContext(r.Context(), "idp returned an error",
		slog.String("error", errorType), slog.String("description", errorDesc))
	a.redirectWithError(w, r)
}

func (a *Authenticator) onUnauthorized(w http.ResponseWriter, r *http.Request, desc, _ string) {
	a.logger.WarnContext(r.Context(), "oidc login failed", slog.String("reason", desc))
	a.redirectWithError(w, r)
}

func (a *Authenticator) redirectWithError(w http.ResponseWriter, r *http.Request) {
	u, err := url.Parse(a.cfg.PostLoginURL)
	if err != nil {
		http.Error(w, "authentication failed", http.StatusUnauthorized)
		return
	}
	q := u.Query()
	q.Set("auth_error", "1")
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func randomToken() string {
	var b [32]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read has never returned an error since Go 1.24
	return base64.RawURLEncoding.EncodeToString(b[:])
}
