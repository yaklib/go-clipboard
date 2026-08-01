// clipwatch prints the clipboard on every change, or, given a command, runs
// it with the clipboard contents on stdin — like `wl-paste --watch cmd`.
//
//	clipwatch                        # print each new clipboard value
//	clipwatch notify-send hi         # run a command on each change
//	clipwatch -backend=termux        # watch the Android system clipboard
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"

	"codeberg.org/yaklib/go-clipboard"
)

func main() {
	backend := flag.String("backend", "", "clipboard backend: auto (default), x11, termux, darwin")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: %s [-backend=name] [command [args...]]\n\nPrints the clipboard on every change, or pipes it to command's stdin.\n\n", filepath.Base(os.Args[0]))
		flag.PrintDefaults()
	}
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	cb, err := clipboard.OpenBackend(ctx, *backend)
	if err != nil {
		log.Fatal(err)
	}
	ch := cb.Changes()
	args := flag.Args()
	for text := range ch {
		if len(args) == 0 {
			fmt.Println(text)
			continue
		}
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Stdin = strings.NewReader(text)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			log.Print(err)
		}
	}
}
