// Package actor defines who is acting in the application. It is a domain
// concept: it depends neither on OIDC nor on the identity provider.
package actor

import "context"

// Actor is the person performing an action.
type Actor struct {
	ID    string // stable identifier at the IdP (sub claim)
	Email string
	Name  string
}

type ctxKey struct{}

// WithActor stores the actor in the request context.
func WithActor(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, ctxKey{}, a)
}

// FromContext returns the request's actor, if authenticated.
func FromContext(ctx context.Context) (Actor, bool) {

	a, ok := ctx.Value(ctxKey{}).(Actor)
	return a, ok
}
