// Command pane-signal serves a blind mailbox behind a TLS reverse proxy.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"pane/daemon/internal/signalrelay"
	"pane/daemon/internal/version"
)

func parseArgs(args []string, out io.Writer) (signalrelay.Config, string) {
	var cfg signalrelay.Config
	f := flag.NewFlagSet("pane-signal", flag.ExitOnError)
	printVersion := f.Bool("version", false, "print the version and exit")
	addr := f.String("listen", "127.0.0.1:8080", "HTTP host:port")
	f.IntVar(&cfg.MaxChannels, "max-channels", 2048, "maximum live channels")
	f.IntVar(&cfg.MaxPerChannel, "max-per-channel", 16, "messages retained per channel")
	f.DurationVar(&cfg.TTL, "ttl", time.Minute, "retention (clamped to 10s..120s)")
	f.Int64Var(&cfg.MaxBodyBytes, "max-body-bytes", signalrelay.MaxBody, "POST limit (maximum 16384)")
	f.Parse(args)
	if *printVersion && f.NArg() == 0 {
		fmt.Fprintln(out, version.Format("pane-signal"))
		return cfg, ""
	}
	_, port, err := net.SplitHostPort(*addr)
	_, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || cfg.MaxChannels < 1 || cfg.MaxPerChannel < 1 || cfg.MaxBodyBytes < 1 || f.NArg() != 0 {
		log.Fatal("expected host:port and positive limits")
	}
	cfg.TTL = max(10*time.Second, cfg.TTL)
	return cfg, *addr
}

func main() {
	cfg, addr := parseArgs(os.Args[1:], os.Stdout)
	if addr == "" {
		return
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	relay := signalrelay.New(cfg)
	srv := &http.Server{Handler: relay, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 45 * time.Second, MaxHeaderBytes: 8192}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = srv.Close()
				return
			case <-ticker.C:
				relay.Sweep()
			}
		}
	}()
	log.Printf("pane-signal listening on %s", ln.Addr())
	if err = srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
