// Command paned serves the current user's Pane LAN instance.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/server"
)

func main() {
	var c server.Config
	flag.StringVar(&c.DataDir, "data-dir", admin.DefaultDir(), "dedicated private directory")
	flag.StringVar(&c.MTLSAddr, "mtls-addr", ":44771", "business IP:port")
	flag.StringVar(&c.PairAddr, "pair-addr", ":44772", "pairing IP:port")
	flag.StringVar(&c.AdminAddr, "admin-addr", "127.0.0.1:0", "local management loopback IP:port")
	flag.BoolVar(&c.DisableMDNS, "disable-mdns", false, "disable local multicast announcements")
	flag.StringVar(&c.FFmpegDir, "ffmpeg-dir", "", "directory containing ffmpeg.exe and ffprobe.exe (default PATH)")
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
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
