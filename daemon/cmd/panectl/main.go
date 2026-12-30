// Command panectl administers paned and can inspect blocked shares offline.
package main

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	qr "github.com/skip2/go-qrcode"
	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/pairing"
	"pane/daemon/internal/store"
	"pane/daemon/internal/version"
)

const usage = `panectl --version
panectl [--data-dir DIR] status | devices | revoke DEVICE
panectl [--data-dir DIR] pair [--ttl 5m] [--lan-hint IP:PORT]
panectl [--data-dir DIR] update check | install | status
panectl [--data-dir DIR] wan status | disable
panectl [--data-dir DIR] wan probe [--json]
panectl [--data-dir DIR] wan enable [--overlay] [--endpoint host:port]
panectl [--data-dir DIR] wan set [--overlay=true|false] [--endpoint host:port]
panectl [--data-dir DIR] remote status | disable
panectl [--data-dir DIR] remote-control status | disable | stop
panectl [--data-dir DIR] remote-control enable [--no-input] [--no-clipboard] [--allow-audio=true|false]
panectl [--data-dir DIR] remote-control --allow-audio=true|false
panectl [--data-dir DIR] remote [enable | set] [--signal-url HTTPS_ORIGIN | --clear-signal-url] [--stun host:port,...]
Use --stun= to clear all STUN servers. The same options are available under wan.
panectl [--data-dir DIR] share list | remove SHARE
panectl share repair [--data-dir DIR] [--forget SHARE] [--human]
panectl share forget-unavailable SHARE [--data-dir DIR] [--human]
Offline repair requires a stopped daemon. Inspect before forgetting a share.
Exit 0 means no unavailable shares remain, 2 means some remain, 1 means failure.
panectl [--data-dir DIR] share add SHARE PATH [--browse --search --stat --preview --download --upload --organize --recycle]
panectl [--data-dir DIR] share update SHARE [--browse --search --stat --preview --download --upload --organize --recycle]
panectl [--data-dir DIR] trash list | restore ID | recycle ID [ID ...] | prune
--recycle allows phone tags. Only trash recycle ID moves an item to the Windows Recycle Bin.
Only named permissions are enabled. Pairing requires confirmation after comparing the six digits.`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil && !errors.Is(err, flag.ErrHelp) {
		if errors.Is(err, errUnavailable) {
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	f := flag.NewFlagSet("panectl", flag.ContinueOnError)
	f.SetOutput(out)
	f.Usage = func() { fmt.Fprintln(out, usage) }
	dir := f.String("data-dir", admin.DefaultDir(), "paned data directory")
	printVersion := f.Bool("version", false, "print the version and exit")
	if err := f.Parse(args); err != nil {
		return err
	}
	args = f.Args()
	if *printVersion {
		if len(args) != 0 {
			return errors.New(usage)
		}
		_, err := fmt.Fprintln(out, version.Format("panectl"))
		return err
	}
	if len(args) == 0 {
		return errors.New(usage)
	}
	cmd := args[0]
	if cmd == "remote" {
		cmd = "wan"
		if len(args) == 1 {
			args = append(args, "status")
		} else if strings.HasPrefix(args[1], "-") {
			args = append([]string{"remote", "set"}, args[1:]...)
		}
	}
	var body any
	switch {
	case len(args) == 1 && (cmd == "devices" || cmd == "status"):
	case len(args) == 2 && cmd == "update" && (args[1] == "check" || args[1] == "install" || args[1] == "status"):
	case len(args) == 2 && cmd == "revoke":
		body = admin.ID{ID: args[1]}
	case cmd == "pair", cmd == "wan" && len(args) >= 2:
	case cmd == "remote-control" && len(args) >= 2:
		switch args[1] {
		case "status", "disable", "stop":
			if len(args) != 2 {
				return errors.New(usage)
			}
			cmd += "/" + args[1]
		case "--allow-audio=true", "--allow-audio=false":
			if len(args) != 2 {
				return errors.New(usage)
			}
			cmd += "/update"
			body = admin.RemoteControlUpdate{AllowAudio: new(args[1] == "--allow-audio=true")}
		case "enable":
			v := store.RemoteControlSettings{Enabled: true, AllowInput: true, AllowClipboard: true}
			for _, flag := range args[2:] {
				switch flag {
				case "--no-input":
					v.AllowInput = false
				case "--no-clipboard":
					v.AllowClipboard = false
				case "--allow-audio=true", "--allow-audio=false":
					v.AllowAudio = flag == "--allow-audio=true"
				default:
					return errors.New(usage)
				}
			}
			cmd += "/update"
			body = v
		default:
			return errors.New(usage)
		}
	case cmd == "trash" && len(args) >= 2:
		switch {
		case len(args) == 2 && (args[1] == "list" || args[1] == "prune"):
			cmd = "trash/" + args[1]
		case len(args) == 3 && args[1] == "restore" && args[2] != "":
			cmd, body = "trash/restore", admin.ID{ID: args[2]}
		case len(args) >= 3 && args[1] == "recycle":
			cmd = "trash/confirm"
		default:
			return errors.New(usage)
		}
	case cmd == "share" && len(args) >= 2:
		if args[1] == "repair" || args[1] == "forget-unavailable" {
			return repairShares(*dir, args[1:], out)
		}
		cmd += "/" + args[1]
		switch {
		case cmd == "share/list" && len(args) == 2:
		case cmd == "share/remove" && len(args) == 3:
			body = admin.ID{ID: args[2]}
		case cmd == "share/add" && len(args) >= 4, cmd == "share/update" && len(args) >= 3:
			flags := args[3:]
			var path string
			if cmd == "share/add" {
				var err error
				path, err = filepath.Abs(args[3])
				if args[3] == "" || err != nil {
					return errors.New("invalid share path")
				}
				flags = args[4:]
			}
			var p files.Permissions
			f := flag.NewFlagSet(cmd, flag.ContinueOnError)
			f.SetOutput(out)
			for name, field := range map[string]*bool{"browse": &p.Browse, "stat": &p.Stat, "search": &p.Search, "preview": &p.Preview, "upload": &p.Upload, "download": &p.Download, "organize": &p.Organize, "recycle": &p.Recycle} {
				f.BoolVar(field, name, false, "enable "+name)
			}
			if err := f.Parse(flags); err != nil {
				return err
			}
			if f.NArg() != 0 {
				return errors.New(usage)
			}
			if cmd == "share/update" {
				if p == (files.Permissions{}) {
					return errors.New("select at least one share permission")
				}
				body = admin.ShareUpdate{ID: args[2], Permissions: p}
			} else {
				body = admin.Share{ID: args[2], Path: path, Permissions: p}
			}
		default:
			return errors.New(usage)
		}
	default:
		return errors.New(usage)
	}
	c, err := admin.Dial(*dir)
	if err != nil {
		return err
	}
	defer c.Close()
	if cmd == "trash/confirm" {
		return recycleTrash(ctx, c, args[2:], out)
	}
	if cmd == "update" {
		return update(ctx, c, args[1], out)
	}
	if cmd == "wan" {
		return wan(ctx, c, args[1:], out)
	}
	if cmd == "pair" {
		return pair(ctx, c, args[1:], in, out)
	}
	if req, ok := body.(admin.ShareUpdateRequest); ok {
		// Keep the local grant and root identity out of command output.
		if _, err = c.UpdateShare(ctx, req); err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, "{}")
		return err
	}
	var result jsontext.Value
	if err = c.Call(ctx, cmd, body, &result); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(result))
	return err
}

func recycleTrash(ctx context.Context, c *admin.Client, ids []string, out io.Writer) error {
	var items []admin.AdminTrashItem
	if err := c.Call(ctx, "trash/list", nil, &items); err != nil {
		return err
	}
	refs := make(map[string]string, len(items))
	for _, item := range items {
		refs[item.ID] = item.ReviewRef
	}
	seen := make(map[string]bool)
	for _, id := range ids {
		if id == "" || seen[id] {
			return errors.New(usage)
		}
		seen[id] = true
	}
	var result admin.RecycleResult
	// Use the same snapshot for all batches, including after partial failures.
	for len(ids) > 0 {
		batch := ids[:min(256, len(ids))]
		req := admin.RecycleRequest{IDs: batch, ReviewRefs: make(map[string]string)}
		for _, id := range batch {
			req.ReviewRefs[id] = refs[id]
		}
		var r admin.RecycleResult
		if err := c.Call(ctx, "trash/confirm", req, &r); err != nil {
			return err
		}
		result.Recycled = append(result.Recycled, r.Recycled...)
		result.Failed = append(result.Failed, r.Failed...)
		result.Missing = append(result.Missing, r.Missing...)
		if r.Code != "" {
			result.Code = r.Code
		}
		ids = ids[len(batch):]
	}
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintln(out, string(data)); err != nil {
		return err
	}
	if len(result.Failed) > 0 {
		return fmt.Errorf("%d trash item(s) failed. Refresh and review the list before retrying.", len(result.Failed))
	}
	return nil
}

func update(ctx context.Context, c *admin.Client, action string, out io.Writer) error {
	// Check on demand for a standalone install. Status is also available to
	// other clients during a long download.
	status, err := c.Update(ctx, "status")
	if err != nil {
		return err
	}
	busy := status.State == "checking" || status.State == "downloading"
	if !busy && (action == "check" || action == "install" && status.State != "available") {
		status, err = c.Update(ctx, "check")
	}
	for err == nil && action != "status" {
		if action == "install" && status.State == "available" {
			status, err = c.Update(ctx, "install")
			continue
		}
		if status.State != "checking" && status.State != "downloading" {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(350 * time.Millisecond):
			status, err = c.Update(ctx, "status")
		}
	}
	if err != nil {
		return err
	}
	data, err := json.Marshal(status)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintln(out, string(data)); err == nil && action != "status" && status.Error != "" {
		return errors.New(status.Error)
	}
	return err
}

func wan(ctx context.Context, c *admin.Client, args []string, out io.Writer) error {
	var status admin.WANStatus
	var patch admin.WANUpdate
	var w store.WANSettings
	var err error
	switch args[0] {
	case "probe":
		if len(args) > 2 || len(args) == 2 && args[1] != "--json" {
			return errors.New(usage)
		}
	case "status", "disable":
		if len(args) != 1 {
			return errors.New(usage)
		}
		if args[0] == "disable" {
			patch.Enabled = new(false)
		}
	case "enable", "set":
		f := flag.NewFlagSet("wan "+args[0], flag.ContinueOnError)
		f.SetOutput(out)
		f.BoolVar(&w.AllowOverlay, "overlay", w.AllowOverlay, "allow private overlay connections")
		f.StringVar(&w.CustomEndpoint, "endpoint", w.CustomEndpoint, "external host:port (empty to clear)")
		signalURL := f.String("signal-url", "", "self-hosted HTTPS relay origin")
		clearURL := f.Bool("clear-signal-url", false, "disable rendezvous and clear URL")
		var stunSet bool
		f.Func("stun", "up to four comma-separated or repeated STUN servers", func(value string) error {
			if !stunSet || value == "" {
				w.STUNServers = nil
			}
			stunSet = true
			if value != "" {
				w.STUNServers = append(w.STUNServers, strings.Split(value, ",")...)
			}
			return nil
		})
		if err := f.Parse(args[1:]); err != nil {
			return err
		}
		if f.NArg() != 0 || args[0] == "set" && f.NFlag() == 0 {
			return errors.New(usage)
		}
		if !store.ValidWANEndpoint(w.CustomEndpoint) {
			return errors.New("invalid remote endpoint, expected host:port or [IPv6]:port")
		}
		f.Visit(func(opt *flag.Flag) {
			switch opt.Name {
			case "overlay":
				patch.AllowOverlay = &w.AllowOverlay
			case "endpoint":
				patch.CustomEndpoint = &w.CustomEndpoint
			case "stun":
				patch.STUNServers = &w.STUNServers
			case "signal-url":
				patch.SignalURL = signalURL
				w.SignalURL = *signalURL
			}
		})
		if *clearURL {
			if *signalURL != "" {
				return errors.New("choose either --signal-url or --clear-signal-url")
			}
			patch.SignalURL = new("")
		}
		if !w.Valid() {
			return errors.New("expected an HTTPS signal origin and up to four STUN host:port entries")
		}
		if args[0] == "enable" {
			patch.Enabled = new(true)
		}
	default:
		return errors.New(usage)
	}
	switch args[0] {
	case "probe":
		status, err = c.ProbeWAN(ctx)
		if err == nil && len(args) == 1 {
			lan, ip := strings.Join(status.LANAddresses, ", "), status.ObservedPublicIPv4
			if lan == "" {
				lan = "—"
			}
			if ip == "" {
				ip = "—"
			}
			_, err = fmt.Fprintf(out, "检测时间 / Probe UTC  %s\n外网直连 / WAN enabled  %t\n"+
				"局域网 / LAN  %s\n公网 IPv6 / Global IPv6  %t\nNAT  %s\n"+
				"观测公网 IPv4 / Observed public IPv4  %s\n信令 / Signaling  %s\n"+
				"P2P 就绪提示 / P2P readiness hint  %t\n防火墙 / Firewall TCP %d  checked=%t allowed=%t\n",
				status.LastProbeUTC, status.Settings.Enabled, lan, status.HasGlobalIPv6, status.NATType, ip,
				status.SignalHealth, status.P2PReady, status.Port, status.Firewall.Checked, status.Firewall.Allowed)
			return err
		}
	case "status":
		status, err = c.WANStatus(ctx)
	default:
		status, err = c.PatchWAN(ctx, patch)
	}
	if err != nil {
		return err
	}
	data, err := json.Marshal(status)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(data))
	return err
}

func pair(ctx context.Context, c *admin.Client, args []string, in io.Reader, out io.Writer) error {
	var req admin.InviteRequest
	f := flag.NewFlagSet("pair", flag.ContinueOnError)
	f.SetOutput(out)
	f.StringVar(&req.TTL, "ttl", "5m", "invite lifetime, up to 5m")
	f.StringVar(&req.Hint, "lan-hint", "", "host:port for phone pairing")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New(usage)
	}
	var invite pairing.Invite
	if err := c.Call(ctx, "pair/invite", req, &invite); err != nil {
		return err
	}
	data, err := crypto.Canonical(invite)
	if err != nil {
		return err
	}
	uri := "pane://pair?invite=" + crypto.Encode(data)
	code, err := qr.New(uri, qr.Medium)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(out, "%s\n%s\n%s", data, uri, code.ToSmallString(false)); err != nil {
		return err
	}
	var display pairing.Comparison
	if err = c.Call(ctx, "pair/wait", admin.ID{ID: crypto.SHA256(data)}, &display); err != nil {
		return err
	}
	if display.InviteDigest != crypto.SHA256(data) {
		return pairing.ErrApproval
	}
	if _, err = fmt.Fprintf(out, "设备 %s  核对码 %s\n", display.PhoneDeviceID, display.SAS); err != nil {
		return err
	}
	if _, err = fmt.Fprint(out, "核对码与手机一致并允许配对？ [y/N] "); err != nil {
		return err
	}
	line, e := bufio.NewReader(in).ReadString('\n')
	answer := strings.TrimSpace(line)
	approve := e == nil && (strings.EqualFold(answer, "yes") || strings.EqualFold(answer, "y"))
	if err = c.Call(ctx, "pair/decide", admin.Decision{Comparison: display, Approve: approve}, nil); err != nil {
		return err
	}
	if !approve {
		return pairing.ErrApproval
	}
	_, err = fmt.Fprintln(out, "Paired.")
	return err
}
