package proto

import (
	"bytes"
	"io"
	"testing"
)

// The agent can reply and close as soon as it reads the last byte of the frame.
type closingWriter struct {
	buf bytes.Buffer
}

func (w *closingWriter) Write(p []byte) (int, error) {
	if w.buf.Len() >= 2+len("establish acme ") {
		return 0, io.ErrClosedPipe
	}
	return w.buf.Write(p)
}

func TestWriteEmptyNetwork(t *testing.T) {
	var w closingWriter
	if err := Write(&w, "establish", "acme", ""); err != nil {
		t.Fatal(err)
	}
	frame, err := Read(&w.buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(frame) != "establish acme " {
		t.Fatalf("got %q, want an empty network after acme", frame)
	}
}
