package updater

import (
	"bytes"
	"context"
	"io"
)

type progressKey struct{}

// WithProgress makes package-manager commands run with ctx also copy their
// output to w while they run (the agent streams it to the controller).
func WithProgress(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, progressKey{}, w)
}

// outputTo returns the writer for a command's stdout and stderr: buf, plus
// the progress writer of ctx if there is one.
func outputTo(ctx context.Context, buf *bytes.Buffer) io.Writer {
	if w, ok := ctx.Value(progressKey{}).(io.Writer); ok && w != nil {
		return io.MultiWriter(buf, w)
	}
	return buf
}
