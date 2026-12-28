package server

import (
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"os"
	"strconv"
	"testing"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/idempotency"
	"pane/daemon/internal/media"
	"pane/daemon/internal/scheduler"
	"pane/daemon/internal/signaling"
	"pane/daemon/internal/transfer"
)

func TestSharedVectors(t *testing.T) {
	data, err := os.ReadFile("../../../shared/vectors/v1-interop.json")
	must(t, err)
	var v struct {
		Canonical []struct{ Input, UTF8Hex, SHA256 string }
		Channels  []struct {
			KeyHex, Host, Phone  string
			EpochSeconds, Bucket int64
			Window               []string
		}
		Idempotency []struct {
			Name, SHA256 string
			Body         struct {
				OpType            string
				Target, Arguments jsontext.Value
			}
		}
		Media struct {
			media.Source
			Offset, DataHex string
			TailLength      int64
			Wire            map[string]string
		}
	}
	must(t, json.Unmarshal(data, &v))
	t.Run("RFC8785", func(t *testing.T) {
		if len(v.Canonical) != 2 {
			t.Fatal("expected Unicode and number cases")
		}
		for i, c := range v.Canonical {
			b, err := crypto.Canonical(jsontext.Value(c.Input))
			must(t, err)
			if hex.EncodeToString(b) != c.UTF8Hex || crypto.SHA256(b) != c.SHA256 {
				t.Errorf("case %d = %s, digest %s", i, b, crypto.SHA256(b))
			}
		}
	})
	t.Run("A1", func(t *testing.T) {
		if len(v.Channels) != 2 {
			t.Fatal("expected two independent pairs")
		}
		for _, c := range v.Channels {
			key, err := hex.DecodeString(c.KeyHex)
			must(t, err)
			if len(c.Window) != 3 {
				t.Fatal("expected adjacent buckets")
			}
			for i, want := range c.Window {
				got, err := signaling.DeriveChannel(key, c.Host, c.Phone, c.EpochSeconds, c.Bucket+int64(i)-1)
				must(t, err)
				if got.ChannelID != want || got.GrantsAuthorization || got.AcceptedOffsets != [3]int{-1, 0, 1} {
					t.Errorf("%s offset %d = %+v", c.Phone, i-1, got)
				}
			}
		}
	})
	t.Run("Idempotency", func(t *testing.T) {
		ops := map[string]string{"rename": "rename", "upload_commit": "upload_commit", "recoverable_delete": "recycle"}
		for _, c := range v.Idempotency {
			op, ok := ops[c.Name]
			if !ok || op != c.Body.OpType {
				t.Fatalf("unexpected operation %q / %q", c.Name, c.Body.OpType)
			}
			delete(ops, c.Name)
			body := idempotency.Body{Target: c.Body.Target, Arguments: c.Body.Arguments}
			got, err := body.Digest(op)
			must(t, err)
			if got != c.SHA256 {
				t.Errorf("%s digest = %s", c.Name, got)
			}
			if op == "upload_commit" {
				var spec transfer.Upload
				var args struct{ UploadID, Size, SHA256, Collision string }
				must(t, json.Unmarshal(c.Body.Target, &spec.Destination))
				must(t, json.Unmarshal(c.Body.Arguments, &args))
				spec.Size, err = strconv.ParseInt(args.Size, 10, 64)
				must(t, err)
				spec.SHA256, spec.Collision = args.SHA256, args.Collision
				commit, err := transfer.CommitBody(spec, args.UploadID).Digest(op)
				must(t, err)
				if commit != got {
					t.Errorf("effective commit digest = %s", commit)
				}
			}
		}
		if len(ops) != 0 {
			t.Fatalf("missing operations %v", ops)
		}
	})
	t.Run("Media", func(t *testing.T) {
		m := v.Media
		offset, err := strconv.ParseInt(m.Offset, 10, 64)
		must(t, err)
		raw, err := hex.DecodeString(m.DataHex)
		must(t, err)
		check := func(kind, id, req, lane string, payload any) {
			t.Helper()
			want := m.Wire[kind]
			_, err := scheduler.Decode([]byte(want))
			must(t, err)
			body, err := crypto.Canonical(payload)
			must(t, err)
			// Validate the production typed message against the embedded v1
			// schemas. Compare canonical bytes independent of struct field order.
			wire, err := scheduler.Encode(scheduler.Message{Version: 1, MessageID: id, RequestID: req, Lane: lane, Payload: body})
			must(t, err)
			got, err := crypto.Canonical(jsontext.Value(wire))
			must(t, err)
			if string(got) != want {
				t.Errorf("%s = %s", kind, got)
			}
		}
		if len(m.Wire) != 5 {
			t.Fatal("expected five media envelopes")
		}
		check("original_range", "m1", "r1", scheduler.Playback, media.OriginalRange{Kind: "original_range", Source: m.Source, Offset: offset, Length: int64(len(raw))})
		check("original_bytes", "m2", "r1", scheduler.Playback, media.OriginalBytes{Kind: "original_bytes", Source: m.Source, Offset: offset, Data: crypto.Encode(raw)})
		check("tail_read", "m3", "r2", scheduler.Playback, media.TailRead{Kind: "tail_read", Source: m.Source, Length: m.TailLength})
		check("cancel", "m4", "r3", scheduler.Control, media.Cancel{Kind: "cancel", Target: "r1"})
		check("media_abort", "m5", "r2", scheduler.Playback, media.Abort{Kind: "media_abort", FileID: m.FileID, Code: files.VersionMismatch})
	})
}
