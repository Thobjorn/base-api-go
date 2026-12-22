package auth_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"api/internal/actor"
	"api/internal/auth"
)

const (
	privateProcedure = "/test.v1.TestService/Private"
	publicProcedure  = "/test.v1.TestService/Public"
)

// rpcHarness serves two Connect procedures behind the authentication
// interceptor. Each one answers with the ID of the caller it sees, or
// "anonymous".
type rpcHarness struct {
	srv   *httptest.Server
	store auth.SessionStore
	calls map[string]*atomic.Int32
}

func newRPCHarness(t *testing.T, store auth.SessionStore) *rpcHarness {
	t.Helper()
	idp := newFakeIdP(t)
	authenticator, err := auth.New(context.Background(), auth.Config{
		Issuer:           idp.issuer(),
		ClientID:         testClientID,
		ClientSecret:     testClientSecret,
		RedirectURL:      "https://localhost/auth/callback",
		Scopes:           []string{"openid"},
		CookieHashKey:    randomBytes(t, 32),
		CookieEncryptKey: randomBytes(t, 32),
		SecureCookies:    true,
		SessionTTL:       time.Hour,
		PostLoginURL:     "https://localhost/h",
		PostLogoutURL:    "https://localhost/bye",
		PublicProcedures: []string{publicProcedure},
		HTTPClient:       idp.srv.Client(),
	}, store, (&auditTrail{}).transaction(store), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}

	h := &rpcHarness{store: store, calls: map[string]*atomic.Int32{
		privateProcedure: new(atomic.Int32),
		publicProcedure:  new(atomic.Int32),
	}}
	server := connect.NewServer(authenticator.Interceptor())
	for _, procedure := range []string{privateProcedure, publicProcedure} {
		server.Register(connect.Method{
			Spec: connect.Spec{Procedure: procedure, StreamType: connect.StreamTypeUnary},
			Handler: func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
				h.calls[spec.Procedure].Add(1)
				if err := stream.Receive(&emptypb.Empty{}); err != nil {
					return err
				}
				caller := "anonymous"
				if act, ok := actor.FromContext(ctx); ok {
					caller = act.ID
				}
				return stream.Send(wrapperspb.String(caller))
			},
		})
	}
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server)
	h.srv = httptest.NewTLSServer(mux)
	t.Cleanup(h.srv.Close)
	return h
}

// call performs a unary Connect call as a browser would (JSON, cookie) and
// returns the Connect error code ("" on success) and the caller seen by the
// procedure.
func (h *rpcHarness) call(t *testing.T, procedure, cookie string) (code, caller string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.srv.URL+procedure, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(body, &e); err != nil || e.Code == "" {
			t.Fatalf("status %d with unexpected body %q", resp.StatusCode, body)
		}
		return e.Code, ""
	}
	if err := json.Unmarshal(body, &caller); err != nil {
		t.Fatalf("decode response %q: %v", body, err)
	}
	return "", caller
}

func (h *rpcHarness) sessionFor(t *testing.T, id string, expiresAt time.Time) string {
	t.Helper()
	sid, err := h.store.Create(context.Background(), auth.Session{
		Actor:     actor.Actor{ID: id},
		ExpiresAt: expiresAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	return sessionCookieName + "=" + sid
}

func TestProcedureIsDeniedWithoutAValidSession(t *testing.T) {
	cases := map[string]func(t *testing.T, h *rpcHarness) string{
		"no cookie":         func(*testing.T, *rpcHarness) string { return "" },
		"unknown session":   func(*testing.T, *rpcHarness) string { return sessionCookieName + "=does-not-exist" },
		"malformed cookie":  func(*testing.T, *rpcHarness) string { return sessionCookieName + `="unterminated` },
		"other cookie only": func(*testing.T, *rpcHarness) string { return "theme=dark" },
		"expired session": func(t *testing.T, h *rpcHarness) string {
			return h.sessionFor(t, "user-1", time.Now().Add(-time.Minute))
		},
	}
	for name, cookie := range cases {
		t.Run(name, func(t *testing.T) {
			h := newRPCHarness(t, auth.NewMemoryStore())

			code, _ := h.call(t, privateProcedure, cookie(t, h))

			if code != connect.CodeUnauthenticated.String() {
				t.Errorf("code = %q, want %q", code, connect.CodeUnauthenticated)
			}
			if h.calls[privateProcedure].Load() != 0 {
				t.Error("the procedure ran without a valid session")
			}
		})
	}
}

func TestProcedureRunsAsTheSessionOwner(t *testing.T) {
	h := newRPCHarness(t, auth.NewMemoryStore())

	code, caller := h.call(t, privateProcedure, h.sessionFor(t, "user-1", time.Now().Add(time.Hour)))

	if code != "" {
		t.Fatalf("code = %q, want success", code)
	}
	if caller != "user-1" {
		t.Errorf("procedure saw caller %q, want user-1", caller)
	}
}

func TestPublicProcedureIsReachableAnonymously(t *testing.T) {
	h := newRPCHarness(t, auth.NewMemoryStore())

	code, caller := h.call(t, publicProcedure, "")

	if code != "" {
		t.Fatalf("code = %q, want success", code)
	}
	if caller != "anonymous" {
		t.Errorf("procedure saw caller %q, want anonymous", caller)
	}
}

func TestPublicProcedureStillKnowsASignedInCaller(t *testing.T) {
	h := newRPCHarness(t, auth.NewMemoryStore())

	_, caller := h.call(t, publicProcedure, h.sessionFor(t, "user-1", time.Now().Add(time.Hour)))

	if caller != "user-1" {
		t.Errorf("procedure saw caller %q, want user-1", caller)
	}
}

func TestProcedureIsDeniedWhenTheSessionStoreIsDown(t *testing.T) {
	h := newRPCHarness(t, failingStore{})

	code, _ := h.call(t, privateProcedure, sessionCookieName+"=any-value")

	if code != connect.CodeUnauthenticated.String() {
		t.Errorf("code = %q, want %q", code, connect.CodeUnauthenticated)
	}
	if h.calls[privateProcedure].Load() != 0 {
		t.Error("the procedure ran although the session could not be checked")
	}
}
