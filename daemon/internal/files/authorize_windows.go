package files

// CheckMutation checks the current policy before even returning a stored
// receipt. The actual effect independently reopens and checks both objects.
func (r *Registry) CheckMutation(device, op string, src, dest Target) error {
	v := r.begin(device)
	defer v.close()
	if op == "recycle" {
		_, err := v.target(src, recycle, 0, shareAll)
		return err
	}
	if _, err := v.parentFor(dest, organize); err != nil {
		return err
	}
	if op == "mkdir" {
		return nil
	}
	if src.FileID != "" || op == "copy" {
		_, err := v.target(src, organize, 0, shareAll)
		return err
	}
	// A successful rename or move will have removed the original leaf.
	_, err := v.parentFor(src, organize)
	return err
}
