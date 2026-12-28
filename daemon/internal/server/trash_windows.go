package server

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"net/http"
	"os"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/recycle"
	"pane/daemon/internal/scheduler"
	"pane/daemon/internal/store"
)

type tagRequest struct {
	ShareID      string            `json:"shareId"`
	RelativePath string            `json:"relativePath"`
	Version      files.FileVersion `json:"fileVersion"`
}

// The auxiliary endpoints share the mTLS policy epoch but carry no envelope.
// Finish all DB work and release policy locks before writing to the network.
func (c *client) trashRequest(w http.ResponseWriter, r *http.Request, op string, raw []byte) {
	if c.device == "" {
		failure(w, "", files.AccessDenied)
		return
	}
	var result any
	var err error
	switch {
	case op == "trash/tag" && r.Method == http.MethodPost:
		req, e := crypto.DecodeWire[tagRequest](raw)
		if e != nil || req.RelativePath == "" || !crypto.ValidID(req.ShareID) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		result, err = c.tagTrash(r.Context(), req)
	case op == "trash/restore" && r.Method == http.MethodPost:
		req, e := crypto.DecodeWire[admin.ID](raw)
		if e != nil || req.ID == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		err = c.server.restoreTrash(c.device, req.ID)
	case op == "trash/list" && r.Method == http.MethodGet:
		var items []admin.AdminTrashItem
		items, _, err = c.server.reviewTrash(r.Context(), c.device, true)
		tags := make([]store.TrashTag, len(items))
		for i, item := range items {
			tags[i] = item.TrashTag
		}
		result = tags
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Context().Err() != nil {
		panic(http.ErrAbortHandler)
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		w.WriteHeader(http.StatusNotFound)
	case err != nil:
		failure(w, "", err)
	case result == nil:
		w.WriteHeader(http.StatusNoContent)
	default:
		send(w, http.StatusOK, result)
	}
}

func (c *client) tagTrash(ctx context.Context, req tagRequest) (store.TrashTag, error) {
	s := c.server
	s.policy.RLock()
	defer s.policy.RUnlock()
	s.trash.Lock()
	defer s.trash.Unlock()
	info, err := s.registry.CheckTrashTag(c.device, files.Path(req.ShareID, req.RelativePath), req.Version)
	if err != nil {
		return store.TrashTag{}, err
	}
	if ctx.Err() != nil {
		return store.TrashTag{}, files.AccessDenied
	}
	return s.db.TagTrash(c.device, store.TrashTag{ShareID: req.ShareID, RelativePath: info.RelativePath, Name: info.Name, IsDirectory: info.IsDirectory, Version: info.Version})
}

func (s *Server) restoreTrash(device, id string) error {
	s.policy.RLock()
	defer s.policy.RUnlock()
	s.trash.Lock()
	defer s.trash.Unlock()
	tag, err := s.db.GetTrash(id)
	if err != nil {
		return err
	}
	if device != "" && !s.registry.CanRestoreTrash(device, files.Path(tag.ShareID, tag.RelativePath)) {
		return files.AccessDenied
	}
	return s.db.DeleteTrash(id)
}

const maxTrashList = 1000

// Only local review gets full paths or inaccessible entries. Prune only on
// positive evidence of absence, never on a permissions or validation error.
func (s *Server) reviewTrash(ctx context.Context, device string, prune bool) ([]admin.AdminTrashItem, int, error) {
	s.policy.RLock()
	defer s.policy.RUnlock()
	s.trash.Lock()
	defer s.trash.Unlock()
	shares := make(map[string]store.Share)
	items := []admin.AdminTrashItem{}
	// Budget the exact wire representation including array delimiters and
	// commas. Even 1000 valid long Windows paths can exceed the client limit.
	remaining := 4 << 20
	if device != "" {
		remaining = scheduler.MaxMessage
	}
	remaining -= 2
	pruned := 0
	for tag, err := range s.db.TrashTags {
		if err != nil {
			return nil, pruned, err
		}
		if ctx.Err() != nil {
			return nil, pruned, ctx.Err()
		}
		share, ok := shares[tag.ShareID]
		if !ok {
			share, err = s.db.GetShare(tag.ShareID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, pruned, err
			}
			shares[tag.ShareID] = share
		}
		full, current, check := files.InspectTrash(share.Path, share.Root, tag.RelativePath)
		if prune && (share.ID == "" || errors.Is(check, os.ErrNotExist)) {
			if err = s.db.DeleteTrash(tag.ID); err != nil {
				return nil, pruned, err
			}
			pruned++
			continue
		}
		// Prune scans the entire table, even beyond the visible response.
		if (prune && device == "") || len(items) == maxTrashList || remaining == 0 {
			continue
		}
		if device != "" && (check != nil || !s.registry.CanBrowseTrash(device, files.Path(tag.ShareID, tag.RelativePath))) {
			continue
		}
		item := admin.AdminTrashItem{TrashTag: tag, FullPath: full, Exists: check == nil, VersionMatches: check == nil && tag.Version == current}
		var wire any = item
		if device != "" {
			wire = tag
		}
		encoded, err := json.Marshal(wire)
		if err != nil {
			return nil, pruned, err
		}
		if len(encoded)+1 > remaining {
			if !prune {
				break
			}
			remaining = 0
			continue
		}
		remaining -= len(encoded) + 1
		items = append(items, item)
		if !prune && (len(items) == maxTrashList || remaining == 0) {
			break
		}
	}
	return items, pruned, nil
}

func (s *Server) recycleTrash(ctx context.Context, ids []string) (admin.RecycleResult, error) {
	var result admin.RecycleResult
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			return result, crypto.ErrWire
		}
		seen[id] = true
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		missing, err := s.recycleOne(ctx, id)
		switch {
		case err != nil:
			result.Failed = append(result.Failed, id)
		case missing:
			result.Missing = append(result.Missing, id)
		default:
			result.Recycled = append(result.Recycled, id)
		}
	}
	return result, nil
}

func (s *Server) recycleOne(ctx context.Context, id string) (bool, error) {
	s.policy.RLock()
	defer s.policy.RUnlock()
	s.trash.Lock()
	defer s.trash.Unlock()
	tag, err := s.db.GetTrash(id)
	if err != nil {
		return false, err
	}
	share, err := s.db.GetShare(tag.ShareID)
	if err != nil {
		return false, err
	}
	_, live, err := files.InspectTrash(share.Path, share.Root, tag.RelativePath)
	if errors.Is(err, os.ErrNotExist) {
		return true, s.db.DeleteTrash(id)
	}
	if err != nil {
		return false, err
	}
	// Local review includes edits to the original. A replacement at the same
	// name needs its own tag before the PC can act on it.
	if live.VolumeSerial != tag.Version.VolumeSerial || live.FileID != tag.Version.FileID {
		return false, files.VersionMismatch
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err = recycle.MoveReviewedToWindowsBin(s.registry, files.Path(share.ID, tag.RelativePath), share.Root, live); err != nil {
		return false, err
	}
	return false, s.db.DeleteTrash(id)
}
