package files

// ReceiptPath is private ledger metadata. It never serves as a file handle.
type ReceiptPath struct {
	ShareID      string `json:"shareId"`
	RelativePath string `json:"relativePath"`
	Grant        string `json:"grant"`
}

type MutationScope struct {
	Source      ReceiptPath `json:"source,omitzero"`
	Destination ReceiptPath `json:"destination,omitzero"`
}

// BindMutation resolves opaque IDs while the original leaf still exists.
// The effect independently reopens and verifies the actual handles again.
func (r *Registry) BindMutation(device, op string, src, dest Target) (MutationScope, error) {
	v := r.begin(device)
	defer v.close()
	var scope MutationScope
	access := organize
	if op != "recycle" {
		d, err := v.parentFor(dest, organize)
		if err != nil {
			return scope, err
		}
		scope.Destination = ReceiptPath{d.owner.ShareID, d.owner.relative(d.parent.path + `\` + d.name), d.owner.grant}
	} else {
		access = recycle
	}
	if op != "mkdir" {
		s, rel, tok, err := v.resolve(src, access)
		if err != nil {
			return scope, err
		}
		o, err := v.openTarget(s, rel, tok, access, 0, shareAll)
		if err != nil {
			return scope, err
		}
		scope.Source = ReceiptPath{s.ShareID, s.relative(o.path), s.grant}
	}
	if !v.current() {
		return scope, AccessDenied
	}
	return scope, nil
}

func (u *UploadStage) ReceiptPath() ReceiptPath {
	return ReceiptPath{u.dest.ShareID, u.dest.RelativePath, u.v.shares[u.dest.ShareID].grant}
}

// CheckReceipt verifies the pinned root, live ancestors and strictest
// covering permissions. Rename and move can have removed the original leaf.
func (r *Registry) CheckReceipt(device, op string, scope MutationScope) error {
	v := r.begin(device)
	defer v.close()
	check := func(path ReceiptPath, permission operation) error {
		s := v.shares[path.ShareID]
		if s == nil || s.grant != path.Grant {
			return AccessDenied
		}
		_, err := v.parentFor(Path(path.ShareID, path.RelativePath), permission)
		return err
	}
	var err error
	switch op {
	case "upload_commit":
		err = check(scope.Destination, upload)
	case "recycle":
		err = check(scope.Source, recycle)
	case "mkdir", "copy", "move", "rename":
		err = check(scope.Destination, organize)
		if err == nil && op != "mkdir" {
			err = check(scope.Source, organize)
		}
	default:
		return AccessDenied
	}
	if !v.current() {
		return AccessDenied
	}
	return err
}
