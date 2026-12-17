// Package apperr définit les catégories d'erreurs applicatives.
//
// Les couches métier enveloppent ces sentinelles (fmt.Errorf("...: %w", ErrNotFound))
// et la couche transport les traduit en codes HTTP via errors.Is / errors.As.
// Ainsi, le métier ne connaît ni HTTP ni Postgres.
package apperr

import (
	"errors"
	"strings"
)

var (
	// ErrNotFound indique qu'une ressource n'existe pas.
	ErrNotFound = errors.New("not found")
	// ErrConflict indique un conflit avec l'état courant (unicité, version...).
	ErrConflict = errors.New("conflict")
)

// FieldError décrit une règle de validation non respectée sur un champ.
type FieldError struct {
	Field   string
	Message string
}

// ValidationError regroupe les erreurs de validation d'une entrée.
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

// Add enregistre une erreur sur un champ.
func (e *ValidationError) Add(field, message string) {
	e.Fields = append(e.Fields, FieldError{Field: field, Message: message})
}

// OrNil retourne nil s'il n'y a aucune erreur, ce qui permet d'écrire
// `return v.OrNil()` sans tomber dans le piège de l'interface error non nil.
func (e *ValidationError) OrNil() error {
	if e == nil || len(e.Fields) == 0 {
		return nil
	}
	return e
}
