//go:build linux

package clipboard

import (
	"context"
	"fmt"
	"os/exec"
	"time"
)

// termuxGet is Termux:API's clipboard reader. It is a shell script that hands
// the request to the Termux:API app over an intent, so one call costs orders
// of magnitude more than a syscall.
const termuxGet = "termux-clipboard-get"

// Termux:API exposes no clipboard-change notification, and unlike darwin's
// NSPasteboard there is no cheap change counter to poll either: every tick
// pays a full intent round-trip and transfers the whole clipboard. Hence an
// interval measured in seconds.
const termuxPollInterval = time.Second * 5

// openTermux watches the Android system clipboard through Termux:API.
//
// Set is deliberately left unimplemented — this backend is a read-only
// source, so it can never write the Android clipboard. Wiring up
// termux-clipboard-set is a separate decision.
func openTermux(ctx context.Context) (*Clipboard, error) {
	last, err := termuxRead(ctx)
	if err != nil {
		return nil, err
	}
	ch := make(chan string)
	go termuxRun(ctx, ch, last)
	return &Clipboard{changes: ch, set: termuxSet}, nil
}

func termuxSet(string) error {
	return ErrReadOnly
}

// termuxRun reports every value that differs from the one before it. last
// starts at whatever the clipboard held when Open ran, so what was already
// there is not reported as a change.
func termuxRun(ctx context.Context, ch chan<- string, last string) {
	defer close(ch)
	t := time.NewTicker(termuxPollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		text, err := termuxRead(ctx)
		// Android refuses clipboard reads to apps that are neither focused
		// nor the active IME, and a refusal arrives as an empty read rather
		// than an error. Empty is therefore ambiguous — genuinely empty
		// clipboard or denied — and reporting it either way would let a
		// transient denial propagate as a clipboard value that wipes the
		// other side. Skip both empties and errors.
		if err != nil || text == "" || text == last {
			continue
		}
		last = text
		select {
		case ch <- text:
		case <-ctx.Done():
			return
		}
	}
}

// termuxRead returns the clipboard exactly as Termux:API reports it. The
// output is not trimmed: ClipboardAPI writes the text with print() and adds
// nothing, so a trailing newline is part of the value, not framing.
func termuxRead(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, termuxGet).Output()
	if err != nil {
		return "", fmt.Errorf("clipboard: %s: %w", termuxGet, err)
	}
	return string(out), nil
}
