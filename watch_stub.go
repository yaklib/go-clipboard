//go:build !linux && !(darwin && cgo)

package clipboard

import (
	"context"
	"fmt"
	"runtime"
)

// open is the fallback for platforms without a backend. darwin lands here
// too when cgo is off (e.g. cross-compiles); the real backend in
// watch_darwin.go needs AppKit via cgo.
func open(context.Context, string) (*Clipboard, error) {
	return nil, fmt.Errorf("clipboard: no backend for %s", runtime.GOOS)
}
