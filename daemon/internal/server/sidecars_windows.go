package server

import (
	"context"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/media"
)

type sidecarList struct {
	Sidecars []files.Sidecar `json:"sidecars"`
}

func (c *client) sidecar(ctx context.Context, op string, raw []byte) (any, error) {
	ref, err := crypto.DecodeWire[media.Source](raw)
	if err != nil || !crypto.ValidID(ref.FileID) || !crypto.ValidID(ref.Version.FileID) || ref.Version.Size < 0 {
		return nil, crypto.ErrWire
	}
	s := c.server
	s.policy.RLock()
	paired := c.pairedDevice(ctx)
	s.policy.RUnlock()
	if !paired {
		return nil, files.AccessDenied
	}
	if op == "media/sidecars" {
		s.trash.RLock()
		defer s.trash.RUnlock()
		trash, err := s.db.TrashPaths()
		if err != nil {
			return nil, err
		}
		items, err := s.registry.Sidecars(ctx, c.device, ref.FileID, ref.Version, trash)
		return sidecarList{items}, err
	}
	reader, err := s.registry.OpenVerifiedReader(ctx, c.device, files.SnapshotID(ref.FileID), files.Preview, &ref.Version)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	check := func() (string, error) {
		s.trash.RLock()
		defer s.trash.RUnlock()
		trash, err := s.db.TrashPaths()
		if err != nil {
			return "", err
		}
		return reader.SidecarFormat(trash)
	}
	format, err := check()
	if err != nil {
		return nil, err
	}
	// Never hold policy or trash locks during a conversion or network write.
	data, err := s.engine.SidecarVTT(ctx, format, reader)
	if err != nil {
		return nil, err
	}
	_, err = check()
	return data, err
}
