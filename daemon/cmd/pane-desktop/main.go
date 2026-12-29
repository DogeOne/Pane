//go:build windows

// Command pane-desktop runs the Pane daemon in a Windows notification-area host.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/desktop"
	"pane/daemon/internal/version"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, desktop.Run)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, out, diagnostics io.Writer, start func(context.Context, desktop.Config) error) int {
	f := flag.NewFlagSet("pane-desktop", flag.ContinueOnError)
	// Avoid echoing arbitrary arguments or a user's private directory.
	f.SetOutput(io.Discard)
	cfg := desktop.Config{}
	f.StringVar(&cfg.DataDir, "data-dir", "", "dedicated current-user directory (default %APPDATA%\\Pane)")
	f.StringVar(&cfg.MTLSAddr, "mtls-addr", ":44771", "business IP:port")
	f.StringVar(&cfg.PairAddr, "pair-addr", ":44772", "pairing IP:port")
	f.BoolVar(&cfg.DisableMDNS, "disable-mdns", false, "disable local multicast announcements")
	f.StringVar(&cfg.FFmpegDir, "ffmpeg-dir", "", "directory containing ffmpeg.exe and ffprobe.exe")
	f.BoolVar(&cfg.StartMinimized, "minimized", false, "start in the notification area without opening a window")
	f.BoolVar(&cfg.StartMinimized, "start-minimized", false, "alias for --minimized")
	printVersion := f.Bool("version", false, "print the version and exit")
	f.Usage = func() {}
	err := f.Parse(args)
	if err == flag.ErrHelp {
		fmt.Fprintln(out, "Usage: pane-desktop [options]")
		f.SetOutput(out)
		f.PrintDefaults()
		f.SetOutput(io.Discard)
		return 0
	}
	if err != nil || f.NArg() != 0 {
		fmt.Fprintln(diagnostics, "Invalid arguments. Run pane-desktop --help.")
		return 2
	}
	if *printVersion {
		fmt.Fprintln(out, version.Format("pane-desktop"))
		return 0
	}
	if cfg.DataDir == "" {
		cfg.DataDir = admin.DefaultDir()
	}
	if err := start(ctx, cfg); err != nil {
		if cfg.StartMinimized {
			fmt.Fprintln(diagnostics, "Pane could not start.")
		} else {
			desktop.ShowError(err)
		}
		return 1
	}
	return 0
}
