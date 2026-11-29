package flyerr

import (
	"context"
	"errors"
)

type GenericErr struct {
	Err      string
	Descript string
	Suggest  string
	DocUrl   string
}

type suggestedError struct {
	err        error
	suggestion string
}

func (e suggestedError) Error() string {
	return e.err.Error()
}

func (e suggestedError) Unwrap() error {
	return e.err
}

func (e suggestedError) Suggestion() string {
	return e.suggestion
}

// WithSuggestion decorates err with user-facing advice while preserving its
// wrapping chain. A nil error or empty suggestion is returned unchanged.
func WithSuggestion(err error, suggestion string) error {
	if err == nil || suggestion == "" {
		return err
	}

	return suggestedError{err: err, suggestion: suggestion}
}

// Code is a stable, machine-readable error class reported in the JSON error
// envelope. The values are a public contract (see docs/json-output.md): add
// new ones freely, but never change the meaning of an existing one.
type Code string

const (
	CodeUsage           Code = "usage"
	CodeNeedsInput      Code = "needs_input"
	CodeUnauthenticated Code = "unauthenticated"
	CodeForbidden       Code = "forbidden"
	CodeNotFound        Code = "not_found"
	CodeConflict        Code = "conflict"
	CodeRateLimited     Code = "rate_limited"
	CodeServerError     Code = "server_error"
	CodeTimeout         Code = "timeout"
	CodeCanceled        Code = "canceled"
	CodeUnchanged       Code = "unchanged"
	CodeError           Code = "error"
)

// ErrorCode is an error that declares its own Code.
type ErrorCode interface {
	error
	ErrorCode() Code
}

type codedError struct {
	err  error
	code Code
}

func (e codedError) Error() string   { return e.err.Error() }
func (e codedError) Unwrap() error   { return e.err }
func (e codedError) ErrorCode() Code { return e.code }

// WithCode tags err with a Code while preserving its wrapping chain, so
// description, suggestion and request ID lookups still see through it. A nil
// error or empty code is returned unchanged.
func WithCode(err error, code Code) error {
	if err == nil || code == "" {
		return err
	}

	return codedError{err: err, code: code}
}

// GetErrorCode returns the outermost Code declared on err's chain, or "" when
// none is.
func GetErrorCode(err error) Code {
	var cerr ErrorCode
	if errors.As(err, &cerr) {
		return cerr.ErrorCode()
	}

	return ""
}

func (e GenericErr) Error() string {
	return e.Err
}

func (e GenericErr) FlyDocURL() string {
	return e.DocUrl
}

func (e GenericErr) Suggestion() string {
	return e.Suggest
}

func (e GenericErr) Description() string {
	return e.Descript
}

type FlyDocUrl interface {
	DocURL() string
}

func GetErrorDocUrl(err error) string {
	var ferr FlyDocUrl
	if errors.As(err, &ferr) {
		return ferr.DocURL()
	}

	return ""
}

// ErrAbort is an error for when the CLI aborts
var ErrAbort = errors.New("abort")

// ErrorDescription is an error with a detailed description that will be printed before the CLI exits
type ErrorDescription interface {
	error
	Description() string
}

func GetErrorDescription(err error) string {
	var ferr ErrorDescription
	if errors.As(err, &ferr) {
		return ferr.Description()
	}

	return ""
}

// ErrorSuggestion is an error with suggested next steps that will be printed before the CLI exits
type ErrorSuggestion interface {
	error
	Suggestion() string
}

func GetErrorSuggestion(err error) string {
	var ferr ErrorSuggestion
	if errors.As(err, &ferr) {
		return ferr.Suggestion()
	}

	return ""
}

func IsCancelledError(err error) bool {
	if errors.Is(err, ErrAbort) {
		return true
	}

	if errors.Is(err, context.Canceled) {
		return true
	}

	// if err == cmd.ErrAbort {
	// 	return true
	// }

	// if err == context.Canceled {
	// 	return true
	// }

	// if merr, ok := err.(*multierror.Error); ok {
	// 	if len(merr.Errors) == 1 && merr.Errors[0] == context.Canceled {
	// 		return true
	// 	}
	// }

	return false
}
