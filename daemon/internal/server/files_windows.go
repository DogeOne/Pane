package server

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/url"
	"strconv"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/idempotency"
	"pane/daemon/internal/recycle"
	"pane/daemon/internal/transfer"
	"pane/daemon/internal/transport/mtls"
)

type target struct {
	ID    string `json:"fileId"`
	Share string `json:"shareId"`
	Path  string `json:"relativePath"`
}

func (t target) ref() files.Target {
	if t.ID != "" {
		return files.ID(t.ID)
	}
	return files.Path(t.Share, t.Path)
}

type page struct {
	Kind    string        `json:"kind"`
	Entries []files.Entry `json:"entries"`
	Next    string        `json:"nextCursor,omitempty"`
}

func parse(data []byte, dst any) error {
	if err := json.Unmarshal(data, dst, json.RejectUnknownMembers(true)); err != nil {
		return crypto.ErrWire
	}
	return nil
}

func browseOrder(raw string) (files.BrowseOrder, error) {
	q, err := url.ParseQuery(raw)
	var order files.BrowseOrder
	if err != nil {
		return order, crypto.ErrWire
	}
	for k, values := range q {
		if len(values) != 1 {
			return order, crypto.ErrWire
		}
		v := values[0]
		switch k {
		case "sortBy":
			if v != "name" && v != "modified" && v != "size" && v != "type" {
				return order, crypto.ErrWire
			}
			order.By = v
		case "sortOrder":
			if v != "asc" && v != "desc" {
				return order, crypto.ErrWire
			}
			order.Desc = v == "desc"
		default:
			return order, crypto.ErrWire
		}
	}
	return order, nil
}

// Call with the policy read lock held to keep unpairing serialized.
func (c *client) pairedDevice(ctx context.Context) bool {
	peer, ok := mtls.Peer(ctx)
	if !ok || !peer.MutualVerification || peer.DeviceID != c.device {
		return false
	}
	device, err := c.server.db.Peer(c.device)
	return err == nil && device.Fingerprint == peer.PeerCertificateKeyFingerprint
}

func (c *client) resolveSearchHit(ctx context.Context, raw []byte) (transfer.SharePath, error) {
	q, err := crypto.DecodeWire[files.ResolveRequest](raw)
	if err != nil {
		return transfer.SharePath{}, err
	}
	s := c.server
	s.policy.RLock()
	defer s.policy.RUnlock()
	if !c.pairedDevice(ctx) {
		return transfer.SharePath{}, files.AccessDenied
	}
	s.trash.RLock()
	defer s.trash.RUnlock()
	trash, err := s.db.TrashPaths()
	if err != nil {
		return transfer.SharePath{}, err
	}
	rel, err := s.registry.ResolveSearchHit(ctx, c.device, q, trash)
	if err != nil {
		return transfer.SharePath{}, err
	}
	return transfer.SharePath{ShareID: q.ShareID, RelativePath: rel}, nil
}

func (c *client) uploadStatus(ctx context.Context, raw []byte) (transfer.CommitStatus, error) {
	q, err := crypto.DecodeWire[transfer.StatusQuery](raw)
	if err != nil {
		return transfer.CommitStatus{}, err
	}
	s := c.server
	s.policy.RLock()
	defer s.policy.RUnlock()
	if !c.pairedDevice(ctx) {
		return transfer.CommitStatus{}, files.AccessDenied
	}
	return transfer.UploadStatus(ctx, s.ledger, s.registry, c.device, q)
}

// All payloads have already passed the embedded v1 schema, including
// required fields, disjoint target alternatives and operation direction.
func (c *client) file(ctx context.Context, op string, data []byte, order files.BrowseOrder) (any, error) {
	reg, device := c.server.registry, c.device
	switch op {
	case "files/browse", "files/search", "files/stat":
		var req struct {
			Kind   string `json:"kind"`
			Target target `json:"target"`
			Query  string `json:"query"`
			Cursor string `json:"cursor"`
		}
		if parse(data, &req) != nil {
			return nil, crypto.ErrWire
		}
		t := req.Target.ref()
		if op == "files/stat" {
			return reg.Stat(device, t)
		}
		const size = 256
		var skip uint64
		if req.Cursor != "" {
			n, e := strconv.ParseUint(req.Cursor, 10, 48)
			if e != nil {
				return nil, crypto.ErrWire
			}
			skip = n
		}
		epoch := reg.PolicyFor(device)
		trash, err := c.server.db.TrashPaths()
		if err != nil {
			return nil, err
		}
		entries, more, err := reg.ListVisiblePage(ctx, device, t, req.Query, int(skip), size, order, trash)
		if err != nil {
			return nil, err
		}
		result := page{Kind: "page"}
		if more {
			result.Next = strconv.FormatUint(skip+size, 10)
		}
		if op == "files/search" {
			entries, err = transfer.Recheck(ctx, reg, device, epoch, entries)
		}
		result.Entries = entries
		return result, err
	case "files/organize", "files/recycle":
		return c.mutate(ctx, op, data)
	case "files/upload/start":
		var req transfer.Upload
		if parse(data, &req) != nil {
			return nil, crypto.ErrWire
		}
		if req.Collision != "keep_both" {
			return nil, files.AccessDenied
		}
		return c.startUpload(req)
	case "files/upload/chunk":
		var req transfer.UploadChunk
		if parse(data, &req) != nil {
			return nil, crypto.ErrWire
		}
		u, err := c.upload(req.UploadID)
		if err != nil {
			return nil, err
		}
		return u.Write(device, req)
	case "files/upload/commit":
		var req transfer.Commit
		if parse(data, &req) != nil {
			return nil, crypto.ErrWire
		}
		if receipt, found, err := transfer.ReplayCommit(ctx, c.server.ledger, reg, device, req); found || err != nil {
			return receipt, err
		}
		u, err := c.upload(req.UploadID)
		if err != nil {
			return nil, err
		}
		return u.Commit(ctx, c.server.ledger, device, req, nil)
	}
	return nil, crypto.ErrWire
}

func (c *client) mutate(ctx context.Context, op string, data []byte) (any, error) {
	var req struct {
		Kind        string              `json:"kind"`
		Source      jsontext.Value      `json:"source"`
		Destination transfer.SharePath  `json:"destination"`
		Target      jsontext.Value      `json:"target"`
		Mode        string              `json:"mode"`
		FailClosed  bool                `json:"failClosed"`
		Binding     idempotency.Binding `json:"binding"`
	}
	if parse(data, &req) != nil {
		return nil, crypto.ErrWire
	}
	reg, device, b := c.server.registry, c.device, req.Binding
	args := map[string]any{}
	body := idempotency.Body{Target: req.Destination, Arguments: args}
	dest := files.Path(req.Destination.ShareID, req.Destination.RelativePath)
	var src target
	if op == "files/recycle" {
		if parse(req.Target, &src) != nil {
			return nil, crypto.ErrWire
		}
		body.Target = req.Target
		args["mode"], args["failClosed"] = req.Mode, req.FailClosed
	} else if len(req.Source) > 0 {
		if parse(req.Source, &src) != nil {
			return nil, crypto.ErrWire
		}
		args["source"] = req.Source
	}
	receipt, found, err := c.server.ledger.ReplayScoped(ctx, device, b, func(raw []byte) (idempotency.Body, error) {
		scope, err := crypto.DecodeWire[files.MutationScope](raw)
		if err != nil {
			return idempotency.Body{}, err
		}
		return body, reg.CheckReceipt(device, b.OpType, scope)
	})
	if found || err != nil {
		return receipt, err
	}
	if op == "files/organize" {
		c.server.trash.RLock()
		defer c.server.trash.RUnlock()
	}
	scope, err := reg.BindMutation(device, b.OpType, src.ref(), dest)
	if err != nil {
		return nil, err
	}
	var trash *files.TrashPaths
	if op == "files/organize" {
		trash, err = c.server.db.TrashPaths()
		if err != nil {
			return nil, err
		}
		relocate := b.OpType == "move" || b.OpType == "rename"
		for _, path := range []files.ReceiptPath{scope.Source, scope.Destination} {
			if trash.Hidden(path.ShareID, path.RelativePath) || relocate && trash.HasUnder(path.ShareID, path.RelativePath) {
				return nil, files.AccessDenied
			}
		}
	}
	raw, err := crypto.Canonical(scope)
	if err != nil {
		return nil, err
	}
	return c.server.ledger.ExecuteScoped(ctx, device, b, body, raw, func(ctx context.Context) (idempotency.State, error) {
		if err := ctx.Err(); err != nil {
			return idempotency.Failed, err
		}
		var err error
		switch b.OpType {
		case "mkdir":
			err = reg.MkdirContext(ctx, device, dest)
		case "copy", "move", "rename":
			err = reg.OrganizeVisible(ctx, device, b.OpType, src.ref(), dest, trash)
		case "recycle":
			_, err = recycle.Delete(reg, device, src.ref())
		default:
			err = crypto.ErrWire
		}
		if errors.Is(err, files.ErrCommitUnknown) {
			return idempotency.Uncertain, err
		}
		if err != nil {
			return idempotency.Failed, err
		}
		return idempotency.Succeeded, nil
	})
}
