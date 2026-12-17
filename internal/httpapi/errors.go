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
)

// ErrorInterceptor traduit les erreurs des services Connect : les handlers
// renvoient leurs erreurs apperr telles quelles, l'intercepteur les convertit
// en erreurs Connect. Il récupère aussi les panics des handlers.
func ErrorInterceptor(logger *slog.Logger) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) (err error) {
			defer func() {
				rv := recover()
				if rv == nil {
					return
				}
				if rv == http.ErrAbortHandler { //nolint:errorlint // sentinelle comparée par valeur, comme net/http
					panic(rv)
				}
				logger.ErrorContext(ctx, "panic recovered",
					slog.String("procedure", spec.Procedure),
					slog.String("panic", fmt.Sprint(rv)),
					slog.String("stack", string(debug.Stack())),
					slog.String("request_id", RequestIDFromContext(ctx)),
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

// toConnectError convertit une erreur applicative en erreur Connect.
// Seule une *connect.Error construite localement est sérialisée : toute
// autre erreur partirait en "unknown" sans message, d'où le repli en internal.
func toConnectError(ctx context.Context, logger *slog.Logger, spec connect.Spec, err error) error {
	// Erreur Connect déjà construite par le handler : on la laisse passer.
	// Une erreur distante (renvoyée par un autre service appelé) ne doit pas
	// être relayée comme notre propre verdict.
	var cerr *connect.Error
	if errors.As(err, &cerr) && !cerr.IsRemote() {
		return cerr
	}

	if verr, ok := asValidation(err); ok {
		return validationError(verr)
	}

	// TODO : ajouter ici les autres types d'apperr (non trouvé, conflit,
	// accès refusé…) avec le code Connect correspondant.

	switch {
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, "request canceled").WithCause(err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, "deadline exceeded").WithCause(err)
	}

	// Erreur inattendue : on journalise, on masque le détail.
	logger.ErrorContext(ctx, "request failed",
		slog.String("procedure", spec.Procedure),
		slog.Any("error", err),
		slog.String("request_id", RequestIDFromContext(ctx)),
	)
	return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
}

// validationError convertit une erreur de validation métier en
// invalid_argument, avec le détail standard google.rpc.BadRequest.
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
		// Échec de sérialisation du détail : le code reste correct.
		return cerr
	}
	return cerr.WithDetail(detail)
}

// asValidation extrait une *apperr.ValidationError de la chaîne d'erreurs.
func asValidation(err error) (*apperr.ValidationError, bool) {
	var verr *apperr.ValidationError
	ok := errors.As(err, &verr)
	return verr, ok
}
