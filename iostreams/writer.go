package iostreams

import "io"

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// NopWriteCloser lets a session close its output without closing the caller's writer.
func NopWriteCloser(w io.Writer) io.WriteCloser { return nopWriteCloser{w} }
