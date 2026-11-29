package uiex

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWithStatusKeepsMessageAndReportsStatus(t *testing.T) {
	inner := fmt.Errorf("failed to list organizations (status %d): %s", 401, `{"message":"Unauthorized"}`)
	err := fmt.Errorf("listing: %w", WithStatus(401, inner))

	assert.Equal(t, `listing: failed to list organizations (status 401): {"message":"Unauthorized"}`, err.Error())
	assert.ErrorIs(t, err, inner)

	var withStatus interface{ HTTPStatus() int }
	assert.True(t, errors.As(err, &withStatus))
	assert.Equal(t, 401, withStatus.HTTPStatus())
}

func TestStatusErrorReportsStatus(t *testing.T) {
	var withStatus interface{ HTTPStatus() int } = &StatusError{Op: "update release", StatusCode: 503}
	assert.Equal(t, 503, withStatus.HTTPStatus())
}
