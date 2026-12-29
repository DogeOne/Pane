package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"net/http"
	"os"
	"strings"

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
		item := admin.AdminTrashItem{TrashTag: tag, FullPath: full, Exists: check == nil, VersionMatches: check == nil && tag.Version == current.FileVersion}
		if device == "" && (check == nil || errors.Is(check, os.ErrNotExist)) {
			item.CurrentSize = current.Size
			item.CurrentMtimeUnixNano = current.MtimeUnixNano
			item.ReviewRef, err = trashReviewRef(tag, current)
			if err != nil {
				return nil, pruned, err
			}
		}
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

// Keep the reviewed values in the reference so confirmation never substitutes
// a newer stat. The identity must still be the tagged one. A zero snapshot
// represents a verified missing item and only permits pruning its tag.
func trashReviewRef(tag store.TrashTag, snapshot files.TrashSnapshot) (string, error) {
	digest, err := crypto.Digest(struct {
		Tag     store.TrashTag
		Current files.TrashSnapshot
	}{tag, snapshot})
	if err != nil {
		return "", err
	}
	b := binary.BigEndian.AppendUint64(nil, uint64(snapshot.Size))
	b = binary.BigEndian.AppendUint64(b, uint64(snapshot.MtimeUnixNano))
	b = binary.BigEndian.AppendUint64(b, uint64(snapshot.ChangeTime))
	return base64.RawURLEncoding.EncodeToString(b) + "." + digest, nil
}

var errReviewStale = errors.New("review_stale")

func reviewedSnapshot(tag store.TrashTag, ref string) (files.TrashSnapshot, error) {
	var snapshot files.TrashSnapshot
	values, _, ok := strings.Cut(ref, ".")
	b, err := base64.RawURLEncoding.DecodeString(values)
	if !ok || err != nil || len(b) != 24 {
		return snapshot, errReviewStale
	}
	snapshot.ChangeTime = int64(binary.BigEndian.Uint64(b[16:]))
	if snapshot.ChangeTime != 0 {
		snapshot.FileVersion = tag.Version
		snapshot.Size = int64(binary.BigEndian.Uint64(b))
		snapshot.MtimeUnixNano = int64(binary.BigEndian.Uint64(b[8:]))
	}
	if want, err := trashReviewRef(tag, snapshot); err != nil || ref != want {
		return snapshot, errReviewStale
	}
	return snapshot, nil
}

func (s *Server) recycleTrash(ctx context.Context, req admin.RecycleRequest) (admin.RecycleResult, error) {
	ids := req.IDs
	var result admin.RecycleResult
	if len(ids) == 0 {
		return result, crypto.ErrWire
	}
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
		missing, err := s.recycleOne(ctx, id, req.ReviewRefs[id])
		if errors.Is(err, errReviewStale) || errors.Is(err, files.VersionMismatch) || errors.Is(err, sql.ErrNoRows) || errors.Is(err, os.ErrNotExist) {
			result.Code = errReviewStale.Error()
		}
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

func (s *Server) recycleOne(ctx context.Context, id, ref string) (bool, error) {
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
	reviewed, err := reviewedSnapshot(tag, ref)
	if err != nil {
		return false, err
	}
	_, current, check := files.InspectTrash(share.Path, share.Root, tag.RelativePath)
	if reviewed.ChangeTime == 0 {
		if !errors.Is(check, os.ErrNotExist) {
			return false, errReviewStale
		}
		return true, s.db.DeleteTrash(id)
	}
	// Detect disappearance or a new hard link before the delete-capable
	// open. The final guard independently checks the original review.
	if check != nil || current != reviewed {
		return false, errReviewStale
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	move := s.recycleItem
	if move == nil {
		move = func(target *files.RecycleTarget) error {
			_, err := recycle.Perform(target, nil)
			return err
		}
	}
	if err = s.registry.WithReviewedTrash(files.Path(share.ID, tag.RelativePath), share.Root, reviewed, move); err != nil {
		return false, err
	}
	return false, s.db.DeleteTrash(id)
}
