package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/desktop"
	"pane/daemon/internal/version"
)

func TestCLI(t *testing.T) {
	for _, tc := range []struct {
		arg, want string
		code      int
	}{
		{"--version", version.Format("pane-desktop") + "\n", 0}, {"--help", "", 0}, {"--unknown=private", "", 2}, {"unexpected", "", 2},
	} {
		var out, diag bytes.Buffer
		code := run(t.Context(), []string{tc.arg}, &out, &diag, nil)
		if code != tc.code || strings.Contains(diag.String(), "private") || code == 0 && diag.Len() != 0 {
			t.Fatal(tc.arg, code)
		}
		if tc.arg == "--help" {
			if !strings.Contains(out.String(), "-minimized") || !strings.Contains(out.String(), "-start-minimized") || !strings.Contains(out.String(), "-version") {
				t.Fatal("missing help")
			}
		} else if out.String() != tc.want {
			t.Fatal(out.String())
		}
	}
}

func TestMinimized(t *testing.T) {
	for _, args := range [][]string{nil, {"--minimized"}, {"--start-minimized"}} {
		var out bytes.Buffer
		var started bool
		code := run(t.Context(), args, &out, &out, func(_ context.Context, cfg desktop.Config) error {
			started = true
			if cfg.StartMinimized != (args != nil) {
				t.Fatalf("unexpected initial window state for %v", args)
			}
			return nil
		})
		if !started || code != 0 || out.Len() != 0 {
			t.Fatalf("unexpected launch for %v", args)
		}
	}
}

func TestConfig(t *testing.T) {
	for _, args := range [][]string{nil, {"--data-dir", "custom", "--pair-addr", "127.0.0.1:2", "--mtls-addr", "127.0.0.1:1", "--disable-mdns", "--ffmpeg-dir", "bin", "--start-minimized"}} {
		var out bytes.Buffer
		var cfg desktop.Config
		if run(t.Context(), args, &out, &out, func(_ context.Context, c desktop.Config) error { cfg = c; return nil }) != 0 || out.Len() != 0 {
			t.Fatal("unexpected CLI output")
		}
		if args == nil {
			if cfg.DataDir != admin.DefaultDir() || cfg.PairAddr != ":44772" || cfg.MTLSAddr != ":44771" {
				t.Fatal("wrong defaults")
			}
		} else if cfg.DataDir != "custom" || cfg.PairAddr != "127.0.0.1:2" || cfg.MTLSAddr != "127.0.0.1:1" || !cfg.DisableMDNS || !cfg.StartMinimized || cfg.FFmpegDir != "bin" {
			t.Fatal("flags ignored")
		}
	}
}
