package cli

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

const remoteUsage = `usage: slipway remote link [-qr] [-server url]
       slipway remote rekey [-server url]

  link   print the remote build page's link, which a phone on the tailnet
         opens to start builds and install them
  rekey  replace the link's key: the old link, any Home Screen app made
         from it, and its push subscriptions stop working at once

  -qr          also print the link as a QR code
  -server url  the slipway API (default: SLIPWAY_SERVER, then http://127.0.0.1:18470)
`

// runRemote is `slipway remote link` and `rekey`. Both ask slipway serve's
// loopback API, which keeps the key.
func runRemote(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, remoteUsage)
		return usagef("want link or rekey")
	}
	op := args[0]
	switch op {
	case "-h", "-help", "--help", "help":
		fmt.Fprint(stdout, remoteUsage)
		return nil
	case "link", "rekey":
	default:
		fmt.Fprint(stderr, remoteUsage)
		return usagef("unknown subcommand %q; want link or rekey", op)
	}
	fs := flag.NewFlagSet("remote "+op, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, remoteUsage) }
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
	var res server.RemoteLinkResponse
	if op == "rekey" {
		err = c.send(ctx, http.MethodPost, "/api/remote/rekey", &res)
	} else {
		err = c.get(ctx, "/api/remote/link", &res)
	}
	if err != nil {
		return err
	}
	if op == "rekey" && res.Link == "" {
		fmt.Fprintln(stderr, "slipway: the old remote build page link no longer opens")
		fmt.Fprintln(stderr, res.Reason)
		return nil
	}
	fmt.Fprintln(stdout, res.Link)
	if op == "rekey" {
		fmt.Fprintln(stderr, "slipway: the old remote build page link no longer opens; add the new one to the Home Screen again")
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
