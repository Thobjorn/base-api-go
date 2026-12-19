// Package apperr defines the application error categories.
//
// Domain layers wrap these sentinels (fmt.Errorf("...: %w", ErrNotFound))
// and the transport layer maps them to protocol codes with errors.Is / errors.As.
// The domain thus knows neither the transport nor Postgres.
package apperr

import (
	"errors"
	"strings"
)

var (
	// ErrNotFound means that a resource does not exist.
	ErrNotFound = errors.New("not found")
	// ErrConflict means a conflict with the current state (uniqueness, version...).
	ErrConflict = errors.New("conflict")
)

// FieldError describes a validation rule that a field does not satisfy.
type FieldError struct {
	Field   string
	Message string
}

// ValidationError groups the validation errors of an input.
type ValidationError struct {
	Fields []FieldError
}

func (e *ValidationError) Error() string {
	parts := make([]string, 0, len(e.Fields))
	for _, f := range e.Fields {
		parts = append(parts, f.Field+": "+f.Message)
	}
	return "validation failed: " + strings.Join(parts, "; ")
}

// Add records an error on a field.
func (e *ValidationError) Add(field, message string) {
	e.Fields = append(e.Fields, FieldError{Field: field, Message: message})
}

// OrNil returns nil when there is no error, so that `return v.OrNil()`
// does not fall into the non-nil error interface trap.
func (e *ValidationError) OrNil() error {
	if e == nil || len(e.Fields) == 0 {
		return nil
	}
	return e
}
