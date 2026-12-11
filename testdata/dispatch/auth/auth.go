// Package auth carries who is calling. A middleware (not part of the fixture) authenticates the
// request and stores the Principal in the context; handlers read it back.
package auth

import (
	"context"
	"errors"
)

type Kind string

const (
	Staff  Kind = "staff"
	Worker Kind = "worker"
)

// Principal is the authenticated caller. For a worker, ID is the worker id.
type Principal struct {
	Kind Kind
	ID   int64
}

type ctxKey struct{}

var ErrForbidden = errors.New("forbidden")

func With(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

func From(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}
