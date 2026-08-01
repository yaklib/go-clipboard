// clipsync keeps clipboards on several machines in sync over TCP.
//
//	clipsync serve [addr]         # listen (default :4444)
//	clipsync sync <host:port>     # connect to a serving peer
//
// Both roles run the same bidirectional loop: local clipboard changes are
// sent to every connected peer, received values are set locally and relayed
// to the other peers. A server therefore acts as a hub: peers connected to
// it converge on one clipboard without knowing about each other. The
// protocol is 4-byte big-endian length + UTF-8 text, both directions.
//
// The connection is plaintext with no authentication: use it on a trusted
// network, or tunnel it (ssh -L, WireGuard, Tailscale).
package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"time"

	"codeberg.org/yaklib/go-clipboard"
)

const maxMsg = 64 << 20

func main() {
	log.SetFlags(log.Ltime)
	backend := flag.String("backend", "", "clipboard backend: auto (default), x11, termux, darwin")
	flag.Usage = func() {
		name := filepath.Base(os.Args[0])
		fmt.Fprintf(os.Stderr, "usage: %s [-backend=name] serve [addr]\n       %s [-backend=name] sync <host:port>\n\n",
			name, name)
		flag.PrintDefaults()
	}
	flag.Parse()
	args := flag.Args()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	cb, err := clipboard.OpenBackend(ctx, *backend)
	if err != nil {
		log.Fatal(err)
	}
	s := &syncer{cb: cb, peers: map[*peer]struct{}{}}
	go s.pump()

	switch {
	case len(args) >= 1 && args[0] == "serve":
		addr := ":4444"
		if len(args) >= 2 {
			addr = args[1]
		}
		if err := s.serve(ctx, addr); err != nil {
			log.Fatal(err)
		}
	case len(args) >= 2 && args[0] == "sync":
		if err := s.connect(ctx, args[1]); err != nil {
			log.Fatal(err)
		}
	default:
		flag.Usage()
		os.Exit(2)
	}
}

// writeTimeout bounds a single send. Without it one peer that stops reading
// (suspended laptop, dead NAT entry) would leave a broadcast blocked forever
// and, since a peer is only removed when its session ends, wedge that slot.
const writeTimeout = 30 * time.Second

// peer is one connected clipsync. Its mutex serializes writes on the
// connection, so concurrent broadcasts cannot interleave two messages on the
// wire and each peer sees values in a consistent order.
type peer struct {
	conn net.Conn
	mu   sync.Mutex
}

func (p *peer) send(text string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return err
	}
	return writeMsg(p.conn, text)
}

// syncer mirrors the local clipboard and every connected peer onto each
// other. last is the most recent value seen from any side; a value equal to
// last is neither re-sent nor re-set, which stops echo loops with peers that
// cannot suppress their own writes and keeps a relay cycle from ping-ponging.
type syncer struct {
	cb *clipboard.Clipboard

	mu    sync.Mutex
	last  string
	peers map[*peer]struct{}
}

// observe records text as the newest value seen anywhere and reports whether
// it is new. Values arriving from two sides at once race here: one wins and
// the other is dropped, so a simultaneous copy on two machines converges on
// an arbitrary one of them rather than merging.
func (s *syncer) observe(text string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if text == s.last {
		return false
	}
	s.last = text
	return true
}

// broadcast sends text to every peer except from (nil to reach all). The
// peer list is snapshotted so the writes happen outside s.mu: a slow peer
// then delays only itself, not the local watcher or the other peers.
func (s *syncer) broadcast(text string, from *peer) {
	s.mu.Lock()
	targets := make([]*peer, 0, len(s.peers))
	for p := range s.peers {
		if p != from {
			targets = append(targets, p)
		}
	}
	s.mu.Unlock()

	for _, p := range targets {
		if err := p.send(text); err != nil {
			log.Printf("send to %s: %v", p.conn.RemoteAddr(), err)
			p.conn.Close() // its session's readMsg fails and unregisters it
			continue
		}
		log.Printf("sent %d bytes to %s", len(text), p.conn.RemoteAddr())
	}
}

// pump forwards local clipboard changes to the connected peers. It runs for
// the whole process lifetime so changes are consumed (and remembered in
// last) even while no peer is connected.
func (s *syncer) pump() {
	for text := range s.cb.Changes() {
		if s.observe(text) {
			s.broadcast(text, nil)
		}
	}
}

func (s *syncer) serve(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	go func() { <-ctx.Done(); ln.Close() }()
	log.Printf("listening on %s", addr)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		log.Printf("peer connected: %s", conn.RemoteAddr())
		go func() {
			if err := s.session(ctx, conn); err != nil && ctx.Err() == nil {
				log.Printf("peer %s: %v", conn.RemoteAddr(), err)
			}
		}()
	}
}

func (s *syncer) connect(ctx context.Context, addr string) error {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return err
	}
	log.Printf("connected to %s", addr)
	err = s.session(ctx, conn)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// session registers conn as a peer, applies received values to the local
// clipboard and relays them to the other peers, until the connection ends.
// Several sessions run concurrently on a server.
func (s *syncer) session(ctx context.Context, conn net.Conn) error {
	p := &peer{conn: conn}
	s.mu.Lock()
	s.peers[p] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.peers, p)
		s.mu.Unlock()
		conn.Close()
	}()
	go func() { <-ctx.Done(); conn.Close() }()

	for {
		text, err := readMsg(conn)
		if err != nil {
			if err == io.EOF {
				return fmt.Errorf("peer disconnected")
			}
			return err
		}
		if !s.observe(text) {
			continue
		}
		// Relay before applying: the local Set is suppressed from Changes by
		// the library, so nothing else would carry this value to the peers
		// that are not the sender.
		s.broadcast(text, p)
		if err := s.cb.Set(text); err != nil {
			if !errors.Is(err, clipboard.ErrReadOnly) {
				return err
			}
			// A read-only backend (termux) still consumes the value into
			// last, so it is not echoed back; it just cannot be applied.
			log.Printf("dropped %d bytes: local clipboard is read-only", len(text))
			continue
		}
		log.Printf("received %d bytes", len(text))
	}
}

func writeMsg(w io.Writer, s string) error {
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(len(s)))
	if _, err := w.Write(head[:]); err != nil {
		return err
	}
	_, err := io.WriteString(w, s)
	return err
}

func readMsg(r io.Reader) (string, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return "", err
	}
	n := binary.BigEndian.Uint32(head[:])
	if n > maxMsg {
		return "", fmt.Errorf("message too large: %d bytes", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}
