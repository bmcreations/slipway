// Package tailnet looks up a Tailscale node's address with the tailscale
// CLI. `slipway build` uses it only when the normal resolver cannot find
// the host in an install link, so that it can still fetch the link the way
// a phone on the tailnet does.
package tailnet

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// candidates are where the CLI lives when it is not on PATH.
var candidates = []string{
	"/opt/homebrew/bin/tailscale",
	"/usr/local/bin/tailscale",
	"/Applications/Tailscale.app/Contents/MacOS/Tailscale",
}

var (
	cliOnce sync.Once
	cliPath string
)

func cli() string {
	cliOnce.Do(func() {
		if p, err := exec.LookPath("tailscale"); err == nil {
			cliPath = p
			return
		}
		for _, c := range candidates {
			if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
				cliPath = c
				return
			}
		}
	})
	return cliPath
}

// ErrNoName means the status lists no node with that DNS name.
var ErrNoName = errors.New("no tailscale node with that name")

type node struct {
	DNSName      string
	TailscaleIPs []string
}

// ParseName finds the address of the node named host, this machine or a
// peer, in `tailscale status --json` output. host may end in a dot or not.
// An IPv4 address is preferred over an IPv6 one.
func ParseName(data []byte, host string) (netip.Addr, error) {
	var st struct {
		Self node
		Peer map[string]node
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return netip.Addr{}, err
	}
	want := strings.TrimSuffix(strings.ToLower(host), ".")
	nodes := []node{st.Self}
	for _, p := range st.Peer {
		nodes = append(nodes, p)
	}
	for _, n := range nodes {
		if want == "" || strings.TrimSuffix(strings.ToLower(n.DNSName), ".") != want {
			continue
		}
		var v6 netip.Addr
		for _, s := range n.TailscaleIPs {
			a, err := netip.ParseAddr(s)
			if err != nil {
				continue
			}
			if a.Is4() {
				return a, nil
			}
			if !v6.IsValid() {
				v6 = a
			}
		}
		if v6.IsValid() {
			return v6, nil
		}
	}
	return netip.Addr{}, ErrNoName
}

// LookupName finds the tailnet address of the node named host by running
// `tailscale status --json`.
func LookupName(ctx context.Context, host string) (netip.Addr, error) {
	bin := cli()
	if bin == "" {
		return netip.Addr{}, errors.New("tailscale CLI not found")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "status", "--json").Output()
	if err != nil {
		return netip.Addr{}, err
	}
	return ParseName(out, host)
}
