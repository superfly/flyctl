package uiex

type DetailedErrors struct {
	Detail string `json:"detail"`
}

// WithStatus wraps err, the error for a failed api.fly.io response with the
// given HTTP status. The message is unchanged; HTTPStatus reports the status,
// so callers can tell a rejected token (401) or an outage (5xx) from other
// failures without parsing the message.
func WithStatus(status int, err error) error {
	return &statusWrapped{status: status, err: err}
}

type statusWrapped struct {
	status int
	err    error
}

func (e *statusWrapped) Error() string { return e.err.Error() }

func (e *statusWrapped) Unwrap() error { return e.err }

// HTTPStatus returns the status of the failed response.
func (e *statusWrapped) HTTPStatus() int { return e.status }

// HTTPStatus returns the status of the failed response.
func (e *StatusError) HTTPStatus() int { return e.StatusCode }
