// Command paned serves the current user's Pane LAN instance.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/server"
	"pane/daemon/internal/version"
)

func parseArgs(args []string, out io.Writer) (server.Config, bool) {
	var c server.Config
	f := flag.NewFlagSet("paned", flag.ExitOnError)
	printVersion := f.Bool("version", false, "print the version and exit")
	f.StringVar(&c.DataDir, "data-dir", admin.DefaultDir(), "dedicated private directory")
	f.StringVar(&c.MTLSAddr, "mtls-addr", ":44771", "business IP:port")
	f.StringVar(&c.PairAddr, "pair-addr", ":44772", "pairing IP:port")
	f.StringVar(&c.AdminAddr, "admin-addr", "127.0.0.1:0", "local management loopback IP:port")
	f.BoolVar(&c.DisableMDNS, "disable-mdns", false, "disable local multicast announcements")
	f.StringVar(&c.FFmpegDir, "ffmpeg-dir", "", "directory containing ffmpeg.exe and ffprobe.exe (default PATH)")
	f.Parse(args)
	if f.NArg() != 0 {
		f.Usage()
		os.Exit(2)
	}
	if *printVersion {
		fmt.Fprintln(out, version.Format("paned"))
	}
	return c, !*printVersion
}

func main() {
	c, start := parseArgs(os.Args[1:], os.Stdout)
	if !start {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, c); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, c server.Config) error {
	srv, err := server.Start(c)
	if err != nil {
		return errors.New("Pane could not start. Check the private directory, share roots and listener settings.")
	}
	select {
	case <-ctx.Done():
	case err = <-srv.Errors():
	}
	if srv.Close() != nil || err != nil {
		return errors.New("Pane stopped with a listener or shutdown error.")
	}
	return nil
}
