//go:build linux

package clipboard

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"sync"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xfixes"
	"github.com/jezek/xgb/xproto"
)

// x11Watcher watches the CLIPBOARD selection using the XFIXES extension (the
// server pushes a SelectionNotify event on every ownership change, so there
// is no polling) and can take the selection over to serve pastes after set.
type x11Watcher struct {
	c     *xgb.Conn
	win   xproto.Window
	queue []xgb.Event // events received while waiting for something else

	mu      sync.Mutex
	ownText []byte // contents served to pasters while we own the selection

	atomClipboard xproto.Atom
	atomUTF8      xproto.Atom
	atomString    xproto.Atom
	atomIncr      xproto.Atom
	atomTargets   xproto.Atom
	atomProp      xproto.Atom // property on our window used for transfers
}

func openX11(ctx context.Context) (*Clipboard, error) {
	w, err := newX11Watcher()
	if err != nil {
		return nil, err
	}
	ch := make(chan string)
	go func() {
		<-ctx.Done()
		w.c.Close()
	}()
	go w.run(ctx, ch)
	return &Clipboard{changes: ch, set: w.set}, nil
}

func (w *x11Watcher) run(ctx context.Context, ch chan<- string) {
	defer close(ch)
	defer w.c.Close()
	for {
		// xfixes.SelectionNotifyEvent: a new owner took the CLIPBOARD.
		ev, err := w.waitEvent(func(e xgb.Event) bool {
			_, ok := e.(xfixes.SelectionNotifyEvent)
			return ok
		})
		if err != nil {
			return
		}
		sn := ev.(xfixes.SelectionNotifyEvent)
		if sn.Owner == w.win {
			continue // our own set; reporting it would loop syncers
		}
		data, ok, err := w.readSelection(w.atomUTF8, sn.Timestamp)
		if err != nil {
			return
		}
		if !ok {
			if data, ok, err = w.readSelection(w.atomString, sn.Timestamp); err != nil {
				return
			}
		}
		w.purgeQueue()
		if !ok {
			continue // owner offers no text
		}
		select {
		case ch <- string(data):
		case <-ctx.Done():
			return
		}
	}
}

// set takes ownership of the CLIPBOARD selection; paste requests are served
// by the event loop until another application takes the selection over.
func (w *x11Watcher) set(text string) error {
	w.mu.Lock()
	w.ownText = []byte(text)
	w.mu.Unlock()
	return xproto.SetSelectionOwnerChecked(w.c, w.win, w.atomClipboard,
		xproto.TimeCurrentTime).Check()
}

func newX11Watcher() (*x11Watcher, error) {
	c, err := connectX11()
	if err != nil {
		return nil, err
	}
	w, err := setupX11(c)
	if err != nil {
		c.Close()
		return nil, err
	}
	return w, nil
}

// connectX11 connects with xgb's own DISPLAY handling, then falls back to
// socket locations xgb's hardcoded /tmp/.X11-unix path misses: Android has no
// /tmp, so on Termux the socket lives in $TMPDIR/.X11-unix, and the termux-x11
// server also listens in the abstract socket namespace.
func connectX11() (*xgb.Conn, error) {
	c, err := xgb.NewConn()
	if err == nil {
		return c, nil
	}
	num, ok := strings.CutPrefix(os.Getenv("DISPLAY"), ":")
	if !ok {
		return nil, err // not a local ":N" display; no alternative sockets
	}
	if i := strings.IndexByte(num, '.'); i >= 0 {
		num = num[:i] // strip screen number
	}
	sockets := []string{"@/tmp/.X11-unix/X" + num}
	if tmp := os.Getenv("TMPDIR"); tmp != "" {
		sockets = append([]string{tmp + "/.X11-unix/X" + num}, sockets...)
	}
	for _, addr := range sockets {
		nc, derr := net.Dial("unix", addr)
		if derr != nil {
			continue
		}
		if c, cerr := xgb.NewConnNet(nc); cerr == nil {
			return c, nil
		}
		nc.Close()
	}
	return nil, err
}

func setupX11(c *xgb.Conn) (*x11Watcher, error) {
	if err := xfixes.Init(c); err != nil {
		return nil, err
	}
	// QueryVersion is required before any other XFIXES request.
	if _, err := xfixes.QueryVersion(c, 5, 0).Reply(); err != nil {
		return nil, err
	}

	win, err := xproto.NewWindowId(c)
	if err != nil {
		return nil, err
	}
	// 1x1 InputOnly child of root, listening for PropertyNotify (needed for
	// INCR transfers).
	screen := xproto.Setup(c).DefaultScreen(c)
	err = xproto.CreateWindowChecked(c, 0, win, screen.Root, 0, 0, 1, 1, 0,
		xproto.WindowClassInputOnly, 0,
		xproto.CwEventMask, []uint32{xproto.EventMaskPropertyChange}).Check()
	if err != nil {
		return nil, err
	}

	w := &x11Watcher{c: c, win: win}
	for _, a := range []struct {
		name string
		dst  *xproto.Atom
	}{
		{"CLIPBOARD", &w.atomClipboard},
		{"UTF8_STRING", &w.atomUTF8},
		{"STRING", &w.atomString},
		{"INCR", &w.atomIncr},
		{"TARGETS", &w.atomTargets},
		{"STDX_CLIPBOARD", &w.atomProp},
	} {
		r, err := xproto.InternAtom(c, false, uint16(len(a.name)), a.name).Reply()
		if err != nil {
			return nil, err
		}
		*a.dst = r.Atom
	}

	err = xfixes.SelectSelectionInputChecked(c, win, w.atomClipboard,
		xfixes.SelectionEventMaskSetSelectionOwner).Check()
	if err != nil {
		return nil, err
	}
	return w, nil
}

// waitEvent returns the next event matching match, queueing others.
// SelectionRequest events (someone pasting while we own the selection) are
// answered inline so pastes are never starved by a pending wait.
func (w *x11Watcher) waitEvent(match func(xgb.Event) bool) (xgb.Event, error) {
	for i, e := range w.queue {
		if match(e) {
			w.queue = append(w.queue[:i], w.queue[i+1:]...)
			return e, nil
		}
	}
	for {
		ev, xerr := w.c.WaitForEvent()
		if ev == nil && xerr == nil {
			return nil, errors.New("clipboard: X connection closed")
		}
		if xerr != nil {
			continue // stray error from an unchecked request
		}
		if req, ok := ev.(xproto.SelectionRequestEvent); ok {
			w.answerRequest(req)
			continue
		}
		if match(ev) {
			return ev, nil
		}
		w.queue = append(w.queue, ev)
	}
}

// answerRequest serves one paste request against ownText, per ICCCM: write
// the converted data to the requestor's property, then notify. Refusal is
// signalled with property None.
func (w *x11Watcher) answerRequest(r xproto.SelectionRequestEvent) {
	prop := r.Property
	if prop == xproto.AtomNone {
		prop = r.Target // obsolete clients; ICCCM says treat target as property
	}
	switch r.Target {
	case w.atomTargets:
		targets := []xproto.Atom{w.atomTargets, w.atomUTF8, w.atomString}
		data := make([]byte, 4*len(targets))
		for i, a := range targets {
			xgb.Put32(data[4*i:], uint32(a))
		}
		xproto.ChangeProperty(w.c, xproto.PropModeReplace, r.Requestor, prop,
			xproto.AtomAtom, 32, uint32(len(targets)), data)
	case w.atomUTF8, w.atomString:
		w.mu.Lock()
		text := w.ownText
		w.mu.Unlock()
		// Chunked append: a single ChangeProperty may not exceed the server's
		// maximum request length, but appends compose to any size and the
		// requestor only reads after our notify below.
		const chunk = 64 << 10
		mode := byte(xproto.PropModeReplace)
		for first := true; first || len(text) > 0; first = false {
			n := min(len(text), chunk)
			xproto.ChangeProperty(w.c, mode, r.Requestor, prop,
				r.Target, 8, uint32(n), text[:n])
			text = text[n:]
			mode = xproto.PropModeAppend
		}
	default:
		prop = xproto.AtomNone // conversion refused
	}
	notify := xproto.SelectionNotifyEvent{
		Time:      r.Time,
		Requestor: r.Requestor,
		Selection: r.Selection,
		Target:    r.Target,
		Property:  prop,
	}
	xproto.SendEvent(w.c, false, r.Requestor, 0, string(notify.Bytes()))
}

// purgeQueue drops queued core events (leftover PropertyNotify/SelectionNotify
// from a finished transfer) but keeps pending XFIXES selection events.
func (w *x11Watcher) purgeQueue() {
	kept := w.queue[:0]
	for _, e := range w.queue {
		if _, ok := e.(xfixes.SelectionNotifyEvent); ok {
			kept = append(kept, e)
		}
	}
	w.queue = kept
}

// getProperty fetches and deletes atomProp from our window.
func (w *x11Watcher) getProperty() (xproto.Atom, []byte, error) {
	r, err := xproto.GetProperty(w.c, true, w.win, w.atomProp,
		xproto.GetPropertyTypeAny, 0, 1<<28).Reply()
	if err != nil {
		return 0, nil, err
	}
	return r.Type, r.Value, nil
}

// readSelection asks the current CLIPBOARD owner to convert to target and
// returns the data. ok is false if the owner cannot provide that target.
func (w *x11Watcher) readSelection(target xproto.Atom, t xproto.Timestamp) (data []byte, ok bool, err error) {
	xproto.ConvertSelection(w.c, w.win, w.atomClipboard, target, w.atomProp, t)

	ev, err := w.waitEvent(func(e xgb.Event) bool {
		sn, ok := e.(xproto.SelectionNotifyEvent)
		return ok && sn.Requestor == w.win
	})
	if err != nil {
		return nil, false, err
	}
	if ev.(xproto.SelectionNotifyEvent).Property == xproto.AtomNone {
		return nil, false, nil // conversion refused
	}

	typ, val, err := w.getProperty()
	if err != nil {
		return nil, false, err
	}
	if typ != w.atomIncr {
		return val, true, nil
	}

	// INCR transfer: our deleting GetProperty above started it; the owner now
	// writes chunks, each announced by PropertyNotify NewValue, until a
	// zero-length chunk marks the end.
	//
	// Queued PropertyNotify events for our property predate that delete (the
	// owner's initial INCR property write already generated one); drop them
	// or the loop below would mistake one for the first chunk.
	kept := w.queue[:0]
	for _, e := range w.queue {
		if pn, isPN := e.(xproto.PropertyNotifyEvent); isPN && pn.Atom == w.atomProp {
			continue
		}
		kept = append(kept, e)
	}
	w.queue = kept

	var out []byte
	for {
		_, err := w.waitEvent(func(e xgb.Event) bool {
			pn, ok := e.(xproto.PropertyNotifyEvent)
			return ok && pn.Atom == w.atomProp && pn.State == xproto.PropertyNewValue
		})
		if err != nil {
			return nil, false, err
		}
		_, chunk, err := w.getProperty()
		if err != nil {
			return nil, false, err
		}
		if len(chunk) == 0 {
			return out, true, nil
		}
		out = append(out, chunk...)
	}
}
