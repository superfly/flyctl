package iostreams

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

type sessionOutput struct {
	bytes.Buffer
	closed bool
}

func (w *sessionOutput) Close() error { w.closed = true; return nil }

func TestNopWriteCloser(t *testing.T) {
	var out sessionOutput
	w := NopWriteCloser(&out)
	_, err := w.Write([]byte("output"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.False(t, out.closed)
	require.Equal(t, "output", out.String())
}
