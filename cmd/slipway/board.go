package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/bmcreations/slipway/internal/server"
)

const boardUsage = `usage: slipway board link [-qr] [-server url]
       slipway board rekey [-server url]

  link    print the board view's link, which a phone on the tailnet opens
  rekey   replace the link's key: the old link stops working at once

  -qr          also print the link as a QR code
  -server url  the slipway API (default: SLIPWAY_SERVER, then http://127.0.0.1:18470)
`

// runBoard is `slipway board link` and `slipway board rekey`. Both ask
// slipway serve's loopback API; neither reads the board itself.
func runBoard(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, boardUsage)
		return usagef("want link or rekey")
	}
	op := args[0]
	switch op {
	case "-h", "-help", "--help", "help":
		fmt.Fprint(stdout, boardUsage)
		return nil
	case "link", "rekey":
	default:
		fmt.Fprint(stderr, boardUsage)
		return usagef("unknown subcommand %q; want link or rekey", op)
	}
	fs := flag.NewFlagSet("board "+op, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, boardUsage) }
	var serverFlag string
	var qr bool
	fs.StringVar(&serverFlag, "server", "", "")
	if op == "link" {
		fs.BoolVar(&qr, "qr", false, "")
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{err}
	}
	if fs.NArg() > 0 {
		return usagef("unexpected argument %q", fs.Arg(0))
	}
	base, err := checkServer(resolveServer(serverFlag, "", os.Getenv("SLIPWAY_SERVER")))
	if err != nil {
		return usageError{err}
	}
	c := newAPIClient(base)
	var res server.BoardLinkResponse
	if op == "rekey" {
		err = c.send(ctx, http.MethodPost, "/api/board/rekey", &res)
	} else {
		err = c.get(ctx, "/api/board/link", &res)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, res.Link)
	if op == "rekey" {
		fmt.Fprintln(stderr, "slipway: the old board link no longer opens")
	}
	if qr {
		q, err := qrcode.New(res.Link, qrcode.Low)
		if err != nil {
			return err
		}
		fmt.Fprint(stdout, q.ToSmallString(false))
	}
	return nil
}
