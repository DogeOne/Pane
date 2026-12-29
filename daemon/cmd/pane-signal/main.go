// Command pane-signal serves a blind mailbox behind a TLS reverse proxy.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"pane/daemon/internal/signalrelay"
)

func main() {
	var cfg signalrelay.Config
	addr := flag.String("listen", "127.0.0.1:8080", "HTTP host:port")
	flag.IntVar(&cfg.MaxChannels, "max-channels", 2048, "maximum live channels")
	flag.IntVar(&cfg.MaxPerChannel, "max-per-channel", 16, "messages retained per channel")
	flag.DurationVar(&cfg.TTL, "ttl", time.Minute, "retention (clamped to 10s..120s)")
	flag.Int64Var(&cfg.MaxBodyBytes, "max-body-bytes", signalrelay.MaxBody, "POST limit (maximum 16384)")
	flag.Parse()
	_, port, err := net.SplitHostPort(*addr)
	_, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || cfg.MaxChannels < 1 || cfg.MaxPerChannel < 1 || cfg.MaxBodyBytes < 1 || flag.NArg() != 0 {
		log.Fatal("expected host:port and positive limits")
	}
	cfg.TTL = max(10*time.Second, cfg.TTL)
	ln, err := net.Listen("tcp", *addr)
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
