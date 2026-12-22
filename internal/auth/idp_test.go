package auth_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testClientID     = "api-client"
	testClientSecret = "api-client-secret"
	testKeyID        = "test-key"
)

// identity is the user who signs in at the fake IdP.
type identity struct {
	Subject string
	Email   string
	Name    string
}

// fakeIdP is a minimal OIDC provider behaving like a real one on the points
// the API relies on: discovery, authorization code flow with mandatory PKCE
// (S256), confidential client authentication, RS256 signed ID tokens, a
// userinfo endpoint protected by the access token, and RP-initiated logout
// through the browser.
// Like many providers (Zitadel's default included), it serves the profile
// through userinfo only: ID tokens carry no profile claims. Its fields let a
// test simulate a faulty or hostile IdP.
type fakeIdP struct {
	t   *testing.T
	srv *httptest.Server
	key *rsa.PrivateKey

	mu   sync.Mutex
	user identity
	// authorizeError makes the authorization endpoint answer with this OAuth
	// error (e.g. access_denied) instead of a code.
	authorizeError string
	// signWith signs ID tokens with another key than the published one.
	signWith *rsa.PrivateKey
	// audience overrides the aud claim of ID tokens.
	audience string
	// noEndSession hides the end session endpoint from the discovery.
	noEndSession bool
	// postLogoutRedirectURI is the post-logout page registered for the API.
	postLogoutRedirectURI string
	// idTokenProfile adds these profile claims to ID tokens, as providers
	// configured to copy them there do.
	idTokenProfile *identity
	// userinfoSubject overrides the sub claim returned by userinfo.
	userinfoSubject string
	// userinfoStatus makes the userinfo endpoint fail with this status.
	userinfoStatus int

	codes          map[string]pendingCode
	accessTokens   map[string]bool
	sessions       map[string]bool
	tokenRequests  int
	endSessionReqs []endSessionRequest
}

// endSessionRequest is a logout request received by the IdP.
type endSessionRequest struct {
	params url.Values
	// fromBrowser is true when the request carried the IdP's own session
	// cookie: the user's browser came, not a server on its behalf.
	fromBrowser bool
}

// idpSessionCookie is the IdP's own login session, set on its domain at the
// authorization step.
const idpSessionCookie = "idp_sso"

type pendingCode struct {
	challenge   string
	redirectURI string
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeIdP{
		t:            t,
		key:          key,
		user:         identity{Subject: "user-1", Email: "ada@example.com", Name: "Ada Lovelace"},
		codes:        map[string]pendingCode{},
		accessTokens: map[string]bool{},
		sessions:     map[string]bool{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("GET /keys", p.keys)
	mux.HandleFunc("GET /authorize", p.authorize)
	mux.HandleFunc("POST /token", p.token)
	mux.HandleFunc("GET /userinfo", p.userinfo)
	// OPs must accept GET and POST at the logout endpoint.
	mux.HandleFunc("GET /end_session", p.endSession)
	mux.HandleFunc("POST /end_session", p.endSession)
	mux.HandleFunc("GET /logged-out", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	// HTTPS, like any real IdP.
	p.srv = httptest.NewTLSServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *fakeIdP) issuer() string { return p.srv.URL }

func (p *fakeIdP) set(fn func(p *fakeIdP)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn(p)
}

func (p *fakeIdP) tokenRequestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tokenRequests
}

func (p *fakeIdP) endSessionRequests() []endSessionRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]endSessionRequest(nil), p.endSessionReqs...)
}

func (p *fakeIdP) discovery(w http.ResponseWriter, _ *http.Request) {
	p.mu.Lock()
	noEndSession := p.noEndSession
	p.mu.Unlock()

	doc := map[string]any{
		"issuer":                                p.issuer(),
		"authorization_endpoint":                p.issuer() + "/authorize",
		"token_endpoint":                        p.issuer() + "/token",
		"jwks_uri":                              p.issuer() + "/keys",
		"userinfo_endpoint":                     p.issuer() + "/userinfo",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
	}
	if !noEndSession {
		doc["end_session_endpoint"] = p.issuer() + "/end_session"
	}
	writeJSON(w, http.StatusOK, doc)
}

func (p *fakeIdP) keys(w http.ResponseWriter, _ *http.Request) {
	pub := p.key.PublicKey
	writeJSON(w, http.StatusOK, map[string]any{
		"keys": []map[string]string{{
			"kty": "RSA",
			"kid": testKeyID,
			"use": "sig",
			"alg": "RS256",
			"n":   b64(pub.N.Bytes()),
			"e":   b64(big.NewInt(int64(pub.E)).Bytes()),
		}},
	})
}

// authorize stands for the login page: the user is considered signed in and
// consents, unless authorizeError is set.
func (p *fakeIdP) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirectURI := q.Get("redirect_uri")
	back, err := url.Parse(redirectURI)
	if err != nil || redirectURI == "" {
		http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
		return
	}
	params := url.Values{"state": {q.Get("state")}}

	p.mu.Lock()
	authorizeError := p.authorizeError
	p.mu.Unlock()

	switch {
	case q.Get("client_id") != testClientID || q.Get("response_type") != "code":
		params.Set("error", "unauthorized_client")
	case q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256":
		params.Set("error", "invalid_request")
		params.Set("error_description", "PKCE with S256 is required")
	case authorizeError != "":
		params.Set("error", authorizeError)
		params.Set("error_description", "internal idp detail that must not reach the browser")
	default:
		code := b64(randomBytes(p.t, 32))
		sso := b64(randomBytes(p.t, 32))
		p.mu.Lock()
		p.codes[code] = pendingCode{challenge: q.Get("code_challenge"), redirectURI: redirectURI}
		p.sessions[sso] = true
		p.mu.Unlock()
		http.SetCookie(w, &http.Cookie{Name: idpSessionCookie, Value: sso, Path: "/", Secure: true, HttpOnly: true})
		params.Set("code", code)
	}
	back.RawQuery = params.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

func (p *fakeIdP) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokenRequests++

	id, secret, ok := r.BasicAuth()
	if !ok {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id != testClientID || secret != testClientSecret {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}

	code := r.PostForm.Get("code")
	pending, found := p.codes[code]
	delete(p.codes, code) // codes are single use
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if r.PostForm.Get("grant_type") != "authorization_code" || !found ||
		r.PostForm.Get("redirect_uri") != pending.redirectURI || b64(sum[:]) != pending.challenge {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}

	audience, signer := testClientID, p.key
	if p.audience != "" {
		audience = p.audience
	}
	if p.signWith != nil {
		signer = p.signWith
	}
	now := time.Now()
	claims := map[string]any{
		"iss":       p.issuer(),
		"sub":       p.user.Subject,
		"aud":       audience,
		"iat":       now.Unix(),
		"auth_time": now.Unix(),
		"exp":       now.Add(5 * time.Minute).Unix(),
	}
	if p.idTokenProfile != nil {
		claims["email"] = p.idTokenProfile.Email
		claims["name"] = p.idTokenProfile.Name
	}
	accessToken := b64(randomBytes(p.t, 32))
	p.accessTokens[accessToken] = true
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  accessToken,
		"token_type":    "Bearer",
		"expires_in":    3600,
		"refresh_token": b64(randomBytes(p.t, 32)),
		"id_token":      signJWT(p.t, signer, claims),
	})
}

// userinfo returns the profile of the user the access token was issued for.
func (p *fakeIdP) userinfo(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()

	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !p.accessTokens[token] {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
		return
	}
	if p.userinfoStatus != 0 {
		writeJSON(w, p.userinfoStatus, map[string]string{"error": "temporarily_unavailable"})
		return
	}
	subject := p.user.Subject
	if p.userinfoSubject != "" {
		subject = p.userinfoSubject
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sub":            subject,
		"email":          p.user.Email,
		"email_verified": true,
		"name":           p.user.Name,
	})
}

// endSession records the logout request, ends the IdP session of the
// browser, then redirects to the registered post-logout page, or to its own
// logout page for an unregistered one.
func (p *fakeIdP) endSession(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	req := endSessionRequest{params: r.Form}
	if c, err := r.Cookie(idpSessionCookie); err == nil && p.sessions[c.Value] {
		req.fromBrowser = true
		delete(p.sessions, c.Value)
	}
	p.endSessionReqs = append(p.endSessionReqs, req)
	registered := p.postLogoutRedirectURI
	p.mu.Unlock()

	http.SetCookie(w, &http.Cookie{Name: idpSessionCookie, Value: "", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true})
	target := p.issuer() + "/logged-out"
	if back := r.Form.Get("post_logout_redirect_uri"); back != "" && back == registered {
		target = back
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// signJWT builds an RS256 JWS with the standard library only.
func signJWT(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	header, err := json.Marshal(map[string]string{"alg": "RS256", "kid": testKeyID, "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	input := b64(header) + "." + b64(payload)
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + b64(sig)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}
