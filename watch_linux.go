//go:build linux

package clipboard

import (
	"context"
	"fmt"
	"os"
	"os/exec"
)

// open picks the backend for this session. Under Termux the two backends are
// both live and watch different clipboards — termux-x11's X selection and the
// Android system clipboard — so callers that care should name one with
// OpenBackend instead of relying on the guess made here.
//
// When a Wayland backend exists, check $WAYLAND_DISPLAY here and prefer it
// over X11.
func open(ctx context.Context, backend string) (*Clipboard, error) {
	switch backend {
	case "", "auto":
		if os.Getenv("DISPLAY") == "" && haveTermuxAPI() {
			return openTermux(ctx)
		}
		return openX11(ctx)
	case "x11":
		return openX11(ctx)
	case "termux":
		return openTermux(ctx)
	default:
		return nil, fmt.Errorf("clipboard: unknown backend %q (have: x11, termux)", backend)
	}
}

func haveTermuxAPI() bool {
	_, err := exec.LookPath(termuxGet)
	return err == nil
}
