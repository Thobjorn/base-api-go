package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/genproto/googleapis/rpc/errdetails"

	"api/internal/apperr"
	"api/internal/httpapi"
)

const procedure = "/test.v1.TestService/Do"

// secret stands for any internal detail (SQL, credentials, stack) that must
// never reach a client.
const secret = "pq: password authentication failed for user app"

// handlerResult runs a handler behind ErrorInterceptor, as a Connect server
// would, and returns the logs written plus what the client would receive.
func handlerResult(ctx context.Context, h connect.ServerFunc) ([]map[string]any, error) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	err := httpapi.ErrorInterceptor(logger)(h)(ctx, connect.Spec{Procedure: procedure}, nil)
	return parseLogs(&buf), err
}

func returning(err error) connect.ServerFunc {
	return func(context.Context, connect.Spec, connect.ServerStream) error { return err }
}

func parseLogs(buf *bytes.Buffer) []map[string]any {
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err == nil {
			entries = append(entries, entry)
		}
	}
	return entries
}

func errorLogs(entries []map[string]any) []map[string]any {
	var out []map[string]any
	for _, e := range entries {
		if e["level"] == slog.LevelError.String() {
			out = append(out, e)
		}
	}
	return out
}

func asConnectError(t *testing.T, err error) *connect.Error {
	t.Helper()
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		t.Fatalf("client would receive %v (%T), want a *connect.Error", err, err)
	}
	return cerr
}

func TestSuccessfulCallIsUntouched(t *testing.T) {
	logs, err := handlerResult(context.Background(), returning(nil))
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if len(errorLogs(logs)) != 0 {
		t.Errorf("a successful call must not log errors, got %v", logs)
	}
}

func TestValidationErrorTellsTheClientWhichFieldsAreInvalid(t *testing.T) {
	verr := &apperr.ValidationError{}
	verr.Add("email", "must be a valid email address")
	verr.Add("name", "must not be empty")

	logs, err := handlerResult(context.Background(), returning(fmt.Errorf("create user: %w", verr)))

	cerr := asConnectError(t, err)
	if cerr.Code() != connect.CodeInvalidArgument {
		t.Fatalf("code = %v, want %v", cerr.Code(), connect.CodeInvalidArgument)
	}

	var got []*errdetails.BadRequest_FieldViolation
	for _, d := range cerr.Details() {
		msg, err := connectproto.UnmarshalErrorDetail(d)
		if err != nil {
			t.Fatalf("unmarshal detail: %v", err)
		}
		if br, ok := msg.(*errdetails.BadRequest); ok {
			got = append(got, br.GetFieldViolations()...)
		}
	}
	want := map[string]string{
		"email": "must be a valid email address",
		"name":  "must not be empty",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d field violations, want %d: %v", len(got), len(want), got)
	}
	for _, v := range got {
		if want[v.GetField()] != v.GetDescription() {
			t.Errorf("violation %q = %q, want %q", v.GetField(), v.GetDescription(), want[v.GetField()])
		}
	}
	if len(errorLogs(logs)) != 0 {
		t.Errorf("invalid input is a client mistake and must not be logged as an error, got %v", logs)
	}
}

func TestMissingResourceIsReportedAsNotFound(t *testing.T) {
	logs, err := handlerResult(context.Background(),
		returning(fmt.Errorf("load order 42 from %s: %w", secret, apperr.ErrNotFound)))

	cerr := asConnectError(t, err)
	if cerr.Code() != connect.CodeNotFound {
		t.Fatalf("code = %v, want %v", cerr.Code(), connect.CodeNotFound)
	}
	if strings.Contains(cerr.Message(), secret) {
		t.Errorf("message %q leaks internal details", cerr.Message())
	}
	if len(errorLogs(logs)) != 0 {
		t.Errorf("a missing resource is an expected outcome and must not be logged as an error, got %v", logs)
	}
}

func TestConflictWithCurrentStateIsReportedAsAlreadyExists(t *testing.T) {
	logs, err := handlerResult(context.Background(),
		returning(fmt.Errorf("insert user via %s: %w", secret, apperr.ErrConflict)))

	cerr := asConnectError(t, err)
	if cerr.Code() != connect.CodeAlreadyExists {
		t.Fatalf("code = %v, want %v", cerr.Code(), connect.CodeAlreadyExists)
	}
	if strings.Contains(cerr.Message(), secret) {
		t.Errorf("message %q leaks internal details", cerr.Message())
	}
	if len(errorLogs(logs)) != 0 {
		t.Errorf("a conflict is an expected outcome and must not be logged as an error, got %v", logs)
	}
}

func TestUnexpectedErrorIsHiddenFromTheClientAndLogged(t *testing.T) {
	logs, err := handlerResult(context.Background(), returning(errors.New(secret)))

	cerr := asConnectError(t, err)
	if cerr.Code() != connect.CodeInternal {
		t.Fatalf("code = %v, want %v", cerr.Code(), connect.CodeInternal)
	}
	if strings.Contains(cerr.Message(), secret) || len(cerr.Details()) != 0 {
		t.Errorf("client would see internal details: message %q, %d details", cerr.Message(), len(cerr.Details()))
	}

	errs := errorLogs(logs)
	if len(errs) != 1 {
		t.Fatalf("got %d error logs, want 1 so that the failure can be investigated: %v", len(errs), logs)
	}
	if errs[0]["procedure"] != procedure {
		t.Errorf("log procedure = %v, want %q", errs[0]["procedure"], procedure)
	}
	if !strings.Contains(fmt.Sprint(errs[0]["error"]), secret) {
		t.Errorf("log error = %v, want the original error", errs[0]["error"])
	}
}

func TestConnectErrorBuiltByTheHandlerIsKept(t *testing.T) {
	_, err := handlerResult(context.Background(),
		returning(connect.NewError(connect.CodePermissionDenied, "only the owner can cancel this order")))

	cerr := asConnectError(t, err)
	if cerr.Code() != connect.CodePermissionDenied {
		t.Errorf("code = %v, want %v", cerr.Code(), connect.CodePermissionDenied)
	}
	if cerr.Message() != "only the owner can cancel this order" {
		t.Errorf("message = %q, want the handler's message", cerr.Message())
	}
}

func TestErrorFromAnotherServiceIsNotRelayedAsOurOwn(t *testing.T) {
	remote := connect.NewError(connect.CodeNotFound, secret).WithRemote()

	logs, err := handlerResult(context.Background(), returning(fmt.Errorf("call billing: %w", remote)))

	cerr := asConnectError(t, err)
	if cerr.Code() != connect.CodeInternal {
		t.Errorf("code = %v, want %v: a dependency's verdict is not ours", cerr.Code(), connect.CodeInternal)
	}
	if strings.Contains(cerr.Message(), secret) {
		t.Errorf("message %q leaks the remote error", cerr.Message())
	}
	if len(errorLogs(logs)) != 1 {
		t.Errorf("got %d error logs, want 1", len(errorLogs(logs)))
	}
}

func TestCanceledRequestIsReportedAsCanceled(t *testing.T) {
	logs, err := handlerResult(context.Background(), returning(fmt.Errorf("query: %w", context.Canceled)))

	if code := connect.CodeOf(err); code != connect.CodeCanceled {
		t.Errorf("code = %v, want %v", code, connect.CodeCanceled)
	}
	if len(errorLogs(logs)) != 0 {
		t.Errorf("a canceled request must not be logged as an error, got %v", logs)
	}
}

func TestExpiredDeadlineIsReportedAsDeadlineExceeded(t *testing.T) {
	_, err := handlerResult(context.Background(), returning(fmt.Errorf("query: %w", context.DeadlineExceeded)))

	if code := connect.CodeOf(err); code != connect.CodeDeadlineExceeded {
		t.Errorf("code = %v, want %v", code, connect.CodeDeadlineExceeded)
	}
}

func TestPanicInHandlerBecomesInternalErrorAndIsLogged(t *testing.T) {
	logs, err := handlerResult(context.Background(), func(context.Context, connect.Spec, connect.ServerStream) error {
		panic(secret)
	})

	cerr := asConnectError(t, err)
	if cerr.Code() != connect.CodeInternal {
		t.Errorf("code = %v, want %v", cerr.Code(), connect.CodeInternal)
	}
	if strings.Contains(cerr.Message(), secret) {
		t.Errorf("message %q leaks the panic value", cerr.Message())
	}
	if len(errorLogs(logs)) != 1 {
		t.Errorf("got %d error logs, want 1", len(errorLogs(logs)))
	}
}

func TestAbortHandlerPanicIsNotSwallowed(t *testing.T) {
	// net/http relies on this panic to abort a response silently.
	defer func() {
		if rv := recover(); rv != http.ErrAbortHandler { //nolint:errorlint // sentinel compared by value, like net/http does
			t.Errorf("recovered %v, want http.ErrAbortHandler to propagate", rv)
		}
	}()
	_, _ = handlerResult(context.Background(), func(context.Context, connect.Spec, connect.ServerStream) error {
		panic(http.ErrAbortHandler)
	})
}
