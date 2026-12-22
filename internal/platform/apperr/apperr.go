// Package apperr defines errors that carry an HTTP-facing kind, so usecases
// stay free of Fiber while handlers can map any module's errors the same way.
package apperr

import (
	"errors"
	"time"
)

type Kind int

const (
	Internal Kind = iota
	Invalid
	Unauthorized
	Forbidden
	NotFound
	Conflict
	TooMany
	Unavailable
)

type Error struct {
	Kind       Kind
	Code       string // stable machine code, e.g. "invalid_credentials"
	Msg        string // safe to show to the user
	RetryAfter time.Duration
}

func (e *Error) Error() string { return e.Code + ": " + e.Msg }

// Is matches on Code so wrapped copies still compare equal to the sentinel.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code
}

func New(k Kind, code, msg string) *Error { return &Error{Kind: k, Code: code, Msg: msg} }

// As returns the *Error inside err, if any.
func As(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}
