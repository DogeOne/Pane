package main

import (
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/store"
)

var errUnavailable = errors.New("unavailable shares remain")

func repairShares(dir string, args []string, out io.Writer) error {
	f := flag.NewFlagSet("share repair", flag.ContinueOnError)
	f.SetOutput(out)
	f.StringVar(&dir, "data-dir", dir, "existing paned data directory")
	human := f.Bool("human", false, "print a human-readable report instead of JSON")
	var id string
	selectID := func(value string) error {
		if id != "" || !crypto.ValidID(value) {
			return errors.New("specify one exact share ID")
		}
		id = value
		return nil
	}
	if args[0] == "forget-unavailable" {
		if len(args) < 2 || selectID(args[1]) != nil {
			return errors.New(usage)
		}
		args = args[1:]
	} else {
		f.Func("forget", "forget one unavailable share by exact ID", selectID)
	}
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New(usage)
	}
	issues, err := store.RepairShares(dir, nil)
	if err != nil {
		return err
	}
	var forgotten *store.UnavailableShare
	for _, issue := range issues {
		if *human {
			if _, err = fmt.Fprintf(out, "%s  %s  %s\n", issue.ShareID, issue.Reason, issue.Path); err != nil {
				return err
			}
			if issue.ParentShareWarning != "" {
				if _, err = fmt.Fprintln(out, "WARNING", issue.ParentShareWarning); err != nil {
					return err
				}
			}
		}
		if issue.ShareID == id {
			forgotten = &issue
		}
	}
	if id != "" {
		if forgotten == nil {
			return store.ErrShareChanged
		}
		issues, err = store.RepairShares(dir, forgotten)
		if err != nil {
			return err
		}
	}
	if *human {
		if forgotten != nil {
			if _, err = fmt.Fprintln(out, "Forgot share", id); err != nil {
				return err
			}
		}
		_, err = fmt.Fprintf(out, "%d unavailable share(s) remain.\n", len(issues))
	} else {
		data, e := json.Marshal(struct {
			Unavailable []store.UnavailableShare `json:"unavailable"`
			Forgotten   *store.UnavailableShare  `json:"forgotten,omitempty"`
		}{issues, forgotten})
		if e != nil {
			return e
		}
		_, err = fmt.Fprintln(out, string(data))
	}
	if err == nil && len(issues) > 0 {
		return errUnavailable
	}
	return err
}
