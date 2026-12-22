package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/genproto/googleapis/rpc/errdetails"

	"api/internal/apperr"
	"api/internal/platform/requestinfo"
)

// ErrorInterceptor translates the errors of Connect services: handlers return
// their apperr errors as is, and the interceptor converts them into Connect
// errors. It also recovers from handler panics.
func ErrorInterceptor(logger *slog.Logger) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) (err error) {
			defer func() {
				rv := recover()
				if rv == nil {
					return
				}
				if rv == http.ErrAbortHandler { //nolint:errorlint // sentinel compared by value, like net/http does
					panic(rv)
				}
				logger.ErrorContext(ctx, "panic recovered",
					slog.String("procedure", spec.Procedure),
					slog.String("panic", fmt.Sprint(rv)),
					slog.String("stack", string(debug.Stack())),
					slog.String("request_id", requestinfo.RequestID(ctx)),
				)
				err = connect.NewError(connect.CodeInternal, "internal error")
			}()

			if callErr := next(ctx, spec, stream); callErr != nil {
				return toConnectError(ctx, logger, spec, callErr)
			}
			return nil
		}
	}
}

// toConnectError converts an application error into a Connect error.
// Only a locally built *connect.Error is serialized: any other error would
// go out as "unknown" without a message, hence the fallback to internal.
func toConnectError(ctx context.Context, logger *slog.Logger, spec connect.Spec, err error) error {
	// Connect error already built by the handler: let it through.
	// A remote error (returned by another service we called) must not be
	// relayed as our own verdict.
	var cerr *connect.Error
	if errors.As(err, &cerr) && !cerr.IsRemote() {
		return cerr
	}

	if verr, ok := asValidation(err); ok {
		return validationError(verr)
	}

	// Expected outcomes: a generic message only, the wrapped error may carry
	// internal details (identifiers, SQL, hosts).
	switch {
	case errors.Is(err, apperr.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, "resource not found").WithCause(err)
	case errors.Is(err, apperr.ErrConflict):
		return connect.NewError(connect.CodeAlreadyExists, "resource conflicts with the current state").WithCause(err)
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, "request canceled").WithCause(err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, "deadline exceeded").WithCause(err)
	}

	// Unexpected error: log it, hide the details from the client.
	logger.ErrorContext(ctx, "request failed",
		slog.String("procedure", spec.Procedure),
		slog.Any("error", err),
		slog.String("request_id", requestinfo.RequestID(ctx)),
	)
	return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
}

// validationError converts a domain validation error into invalid_argument,
// with the standard google.rpc.BadRequest detail.
func validationError(verr *apperr.ValidationError) *connect.Error {
	cerr := connect.NewError(connect.CodeInvalidArgument, "the request contains invalid fields").
		WithCause(verr)

	violations := make([]*errdetails.BadRequest_FieldViolation, 0, len(verr.Fields))
	for _, f := range verr.Fields {
		violations = append(violations, &errdetails.BadRequest_FieldViolation{
			Field:       f.Field,
			Description: f.Message,
		})
	}

	detail, err := connectproto.NewErrorDetail(&errdetails.BadRequest{FieldViolations: violations})
	if err != nil {
		// The detail could not be serialized: the code is still correct.
		return cerr
	}
	return cerr.WithDetail(detail)
}

// asValidation extracts an *apperr.ValidationError from the error chain.
func asValidation(err error) (*apperr.ValidationError, bool) {
	var verr *apperr.ValidationError
	ok := errors.As(err, &verr)
	return verr, ok
}
