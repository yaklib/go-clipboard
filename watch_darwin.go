//go:build darwin && cgo

package clipboard

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework AppKit
#import <AppKit/AppKit.h>
#include <stdlib.h>
#include <string.h>

static long pbChangeCount(void) {
	@autoreleasepool {
		return [[NSPasteboard generalPasteboard] changeCount];
	}
}

// pbGetString returns a malloc'd UTF-8 copy of the pasteboard's string
// contents, or NULL if it holds no text. The caller frees it.
static char *pbGetString(void) {
	@autoreleasepool {
		NSString *s = [[NSPasteboard generalPasteboard] stringForType:NSPasteboardTypeString];
		if (s == nil) {
			return NULL;
		}
		return strdup([s UTF8String]);
	}
}

// pbSetString replaces the pasteboard contents and returns the resulting
// changeCount, or -1 on failure.
static long pbSetString(const char *s) {
	@autoreleasepool {
		NSPasteboard *pb = [NSPasteboard generalPasteboard];
		[pb clearContents];
		if (![pb setString:[NSString stringWithUTF8String:s] forType:NSPasteboardTypeString]) {
			return -1;
		}
		return [pb changeCount];
	}
}
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"
)

// AppKit has no pasteboard change notification, so this backend polls
// changeCount (a cheap integer read) and fetches contents only when the
// count moves.
const darwinPollInterval = 200 * time.Millisecond

type darwinWatcher struct {
	mu       sync.Mutex
	ownCount C.long // changeCount produced by our last Set; its poll tick is skipped
}

func open(ctx context.Context, backend string) (*Clipboard, error) {
	switch backend {
	case "", "auto", "darwin":
	default:
		return nil, fmt.Errorf("clipboard: unknown backend %q (have: darwin)", backend)
	}
	w := &darwinWatcher{ownCount: -1}
	ch := make(chan string)
	go w.run(ctx, ch)
	return &Clipboard{changes: ch, set: w.set}, nil
}

func (w *darwinWatcher) run(ctx context.Context, ch chan<- string) {
	defer close(ch)
	last := C.pbChangeCount() // baseline: don't report what was already there
	t := time.NewTicker(darwinPollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		n := C.pbChangeCount()
		if n == last {
			continue
		}
		last = n
		w.mu.Lock()
		own := n == w.ownCount
		w.mu.Unlock()
		if own {
			continue // our own Set; reporting it would loop syncers
		}
		cs := C.pbGetString()
		if cs == nil {
			continue // owner offers no text
		}
		text := C.GoString(cs)
		C.free(unsafe.Pointer(cs))
		select {
		case ch <- text:
		case <-ctx.Done():
			return
		}
	}
}

func (w *darwinWatcher) set(text string) error {
	cs := C.CString(text)
	defer C.free(unsafe.Pointer(cs))
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ownCount = C.pbSetString(cs); w.ownCount == -1 {
		return errors.New("clipboard: NSPasteboard setString failed")
	}
	return nil
}
