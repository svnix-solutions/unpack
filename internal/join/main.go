// Package join lets machines join a cluster by themselves on first boot.
package join

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

const usage = `Usage:
  unpackd join serve                             Run the join service (on the VPS)
  unpackd join key create --url URL              Create a join string for new nodes
  unpackd join key list                          List join keys
  unpackd join key revoke ID                     Delete a join key
  unpackd join agent                             Join this machine (on a new node)

Add -h to a command for its options.`

// Run executes a join command, e.g. "agent" or "key create".
func Run(args []string) error {
	cmd := strings.Join(args[:min(len(args), 1)], "")
	if cmd == "key" && len(args) > 1 {
		cmd, args = "key "+args[1], args[1:]
	}
	fs := flag.NewFlagSet("unpackd join "+cmd, flag.ContinueOnError)
	dir := fs.String("data", "/var/lib/unpack-join", "data directory")
	socket := fs.String("socket", defaultSocket, "unpackd API socket")

	switch cmd {
	case "serve":
		listen := fs.String("listen", ":8443", "address to listen on")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return serve(*dir, *listen, *socket)

	case "agent":
		var o agentOptions
		fs.StringVar(&o.joinFile, "join-file", "/etc/unpack/join", "file with the join string, deleted after joining")
		fs.StringVar(&o.publicIP, "public-ip", "none", "public IP for ingress: none, auto or an address")
		fs.UintVar(&o.wgPort, "wg-port", 0, "WireGuard port (0 = default, 51820)")
		fs.DurationVar(&o.retry, "retry", 15*time.Second, "wait between attempts")
		fs.DurationVar(&o.readyTimeout, "ready-timeout", 5*time.Minute, "how long to wait for the first sync")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if o.wgPort > 65535 {
			return errors.New("invalid --wg-port")
		}
		if _, err := netip.ParseAddr(o.publicIP); err != nil && o.publicIP != "none" && o.publicIP != "auto" {
			return errors.New("invalid --public-ip")
		}
		o.socket = *socket
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runAgent(ctx, o)

	case "key create":
		url := fs.String("url", "", "address nodes use to reach this service, e.g. https://203.0.113.10:8443")
		name := fs.String("name", "", "machine name (default: the node's hostname)")
		uses := fs.Int("uses", 1, "how many nodes may use the key")
		ttl := fs.Duration("ttl", 24*time.Hour, "how long the key is valid")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *name != "" && (!validName(*name) || *uses != 1) {
			return errors.New("--name must be a lowercase DNS label and can't be combined with --uses")
		}
		if *uses < 1 || *ttl <= 0 {
			return errors.New("--uses and --ttl must be positive")
		}
		_, pin, err := certificate(*dir)
		if err != nil {
			return err
		}
		if _, _, _, err := parseJoin(*url + "#" + pin + ".x"); err != nil {
			return errors.New("--url must look like https://203.0.113.10:8443")
		}
		return withKeys(*dir, func(s *keyStore, save func() error) error {
			secret, k := s.create(*name, *uses, *ttl)
			if err := save(); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "Key %s, valid for %d node(s) until %s. Shown only once:\n",
				k.ID, k.Uses, k.Expires.Format(time.RFC3339))
			fmt.Printf("%s#%s.%s\n", strings.TrimRight(*url, "/"), pin, secret)
			return nil
		})

	case "key list":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return withKeys(*dir, func(s *keyStore, _ func() error) error {
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tNAME\tUSED\tEXPIRES")
			for _, k := range s.Keys {
				fmt.Fprintf(w, "%s\t%s\t%d/%d\t%s\n", k.ID, k.Name, len(k.Nodes), k.Uses, k.Expires.Format(time.RFC3339))
			}
			return w.Flush()
		})

	case "key revoke":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return withKeys(*dir, func(s *keyStore, save func() error) error {
			n := len(s.Keys)
			s.Keys = slices.DeleteFunc(s.Keys, func(k *joinKey) bool { return k.ID == fs.Arg(0) })
			if len(s.Keys) == n {
				return errors.New("no such key")
			}
			return save()
		})
	}
	return errors.New(usage)
}
