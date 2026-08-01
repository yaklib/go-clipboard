// Package clipboard watches and sets the system clipboard, like
// `wl-paste --watch` / `wl-copy` do on Wayland.
//
// Backends are selected per platform at build time (see watch_*.go).
// Currently implemented: X11 (via github.com/jezek/xgb, no cgo) and
// macOS (NSPasteboard polling, cgo).
package clipboard

import (
	"context"
	"errors"
)

// ErrReadOnly is returned by Set on backends that can only watch the
// clipboard, never write it. Callers that mirror a remote clipboard should
// treat it as "drop this value", not as a broken connection: it is a
// permanent property of the backend, not a failure.
var ErrReadOnly = errors.New("clipboard: backend is read-only")

// Clipboard is a live connection to the display server's clipboard.
type Clipboard struct {
	changes <-chan string
	set     func(string) error
}

// Open connects to the display server, picking the backend for this session
// automatically. The connection lives until ctx is cancelled.
func Open(ctx context.Context) (*Clipboard, error) {
	return open(ctx, "")
}

// OpenBackend is Open with the backend named explicitly. "" and "auto" mean
// the automatic choice; the other valid names depend on the platform ("x11"
// and "termux" on linux/android, "darwin" on macOS). Naming the backend
// matters where more than one applies at once — under Termux an X server and
// the Android system clipboard are two different clipboards, and the
// automatic choice between them is only a guess.
func OpenBackend(ctx context.Context, backend string) (*Clipboard, error) {
	return open(ctx, backend)
}

// Changes reports every change of the clipboard made by other applications.
// Changes made through Set are not reported, so a process that mirrors
// remote clipboard updates into Set cannot feed back into itself.
// The channel is closed when ctx is cancelled or the connection breaks.
func (c *Clipboard) Changes() <-chan string {
	return c.changes
}

// Set makes text the clipboard contents. The Clipboard serves paste requests
// from other applications until something else takes the clipboard over, so
// ctx must stay alive for pastes to keep working.
func (c *Clipboard) Set(text string) error {
	return c.set(text)
}

// Watch reports every change of the system clipboard. Each change delivers
// the new clipboard text on the returned channel. The channel is closed when
// ctx is cancelled or the connection to the display server breaks.
func Watch(ctx context.Context) (<-chan string, error) {
	c, err := Open(ctx)
	if err != nil {
		return nil, err
	}
	return c.Changes(), nil
}
