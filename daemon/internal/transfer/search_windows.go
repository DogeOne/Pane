package transfer

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/windows"
	_ "modernc.org/sqlite"
	"pane/daemon/internal/files"
)

// Search is the live recursive baseline. Recheck even the initial matches
// because walking a large tree can outlive child renames and policy changes.
func Search(ctx context.Context, r *files.Registry, device string, target files.Target, query string) ([]files.Entry, error) {
	policy := r.PolicyFor(device)
	hits, err := r.Search(ctx, device, target, query)
	if err != nil {
		return nil, err
	}
	return Recheck(ctx, r, device, policy, hits)
}

// Recheck exchanges each temporary search hit for a fresh grant only if
// its path and the original policy are still current.
func Recheck(ctx context.Context, r *files.Registry, device string, policy context.Context, hits []files.Entry) ([]files.Entry, error) {
	out := make([]files.Entry, 0, len(hits))
	for _, hit := range hits {
		if ctx.Err() != nil || policy.Err() != nil {
			return nil, files.AccessDenied
		}
		e, err := r.SearchHit(device, files.ID(hit.FileID))
		r.Release(device, hit.FileID)
		if err == nil {
			out = append(out, e)
		}
	}
	if ctx.Err() != nil || policy.Err() != nil {
		return nil, files.AccessDenied
	}
	return out, nil
}

// Index is a per-share, in-memory FTS5 database. Neither the database nor
// the directory watcher stores capabilities. Removing and re-adding the
// same share ID never reactivates an old index.
type Index struct {
	db            *sql.DB
	r             *files.Registry
	share, device string
	lifetime      context.Context
	ctx           context.Context
	cancel        context.CancelFunc
	done          chan struct{}
}

const searchSchema = `
 PRAGMA temp_store=MEMORY;
 CREATE TABLE paths(path TEXT PRIMARY KEY, terms TEXT NOT NULL);
 CREATE VIRTUAL TABLE names USING fts5(terms);
 CREATE TRIGGER added AFTER INSERT ON paths BEGIN
   INSERT INTO names(rowid,terms) VALUES(new.rowid,new.terms);
 END;
 CREATE TRIGGER removed AFTER DELETE ON paths BEGIN
   DELETE FROM names WHERE rowid=old.rowid;
 END;`

// Encode one token per folded Unicode code point. Phrase matching then
// implements exact substrings even for one Han character or punctuation,
// with no query-language metacharacters from untrusted text.
func terms(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		b.WriteByte('u')
		b.WriteString(strconv.FormatInt(int64(r), 16))
		b.WriteByte(' ')
	}
	return b.String()
}

func OpenIndex(ctx context.Context, r *files.Registry, device, share string) (*Index, error) {
	return openIndex(ctx, r, device, share, 2*time.Minute)
}

func openIndex(ctx context.Context, r *files.Registry, device, share string, recheck time.Duration) (*Index, error) {
	h, lifetime, err := r.OpenSearchWatch(device, share)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.ExecContext(ctx, searchSchema); err != nil {
		db.Close()
		windows.CloseHandle(h)
		return nil, err
	}
	run, cancel := context.WithCancel(ctx)
	i := &Index{db, r, share, device, lifetime, run, cancel, make(chan struct{})}
	stop := context.AfterFunc(lifetime, cancel)
	ready := make(chan error, 1)
	go func() {
		defer close(i.done)
		defer db.Close()
		defer windows.CloseHandle(h)
		defer stop()
		defer cancel()
		i.watch(h, ready, recheck)
	}()
	if err = <-ready; err != nil {
		i.Close()
		return nil, err
	}
	return i, nil
}

func (i *Index) Close() { i.cancel(); <-i.done }

// Rescan also handles missed changes for which Windows supplied no event.
func (i *Index) Rescan() error { return i.refresh(nil) }

func (i *Index) refresh(changed []string) error {
	tx, err := i.db.BeginTx(i.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	insert, err := tx.PrepareContext(i.ctx, "INSERT OR IGNORE INTO paths(path,terms) VALUES(?,?)")
	if err != nil {
		return err
	}
	defer insert.Close()
	add := func(rel string) error {
		_, err := insert.ExecContext(i.ctx, rel, terms(path.Base(rel)))
		return err
	}
	if len(changed) == 0 {
		if _, err = tx.ExecContext(i.ctx, "DELETE FROM paths"); err != nil {
			return err
		}
		if err = i.r.WalkSearch(i.ctx, i.device, files.Path(i.share, ""), add); err != nil {
			return err
		}
	} else {
		for _, rel := range changed {
			// Binary prefix range covers all descendants of a renamed directory.
			_, err = tx.ExecContext(i.ctx, "DELETE FROM paths WHERE path=? OR (path>=? AND path<?)", rel, rel+"/", rel+"0")
			if err != nil {
				return err
			}
			err = i.r.WalkSearch(i.ctx, i.device, files.Path(i.share, rel), add)
			var code files.Code
			if err != nil && !errors.As(err, &code) {
				return err
			} // removed or inaccessible
		}
	}
	if i.lifetime.Err() != nil {
		return files.AccessDenied
	}
	return tx.Commit()
}

func (i *Index) Search(ctx context.Context, device, query string) ([]files.Entry, error) {
	if query == "" || !utf8.ValidString(query) || utf8.RuneCountInString(query) > 255 {
		return nil, files.InvalidPath
	}
	if i.lifetime.Err() != nil || i.ctx.Err() != nil || i.device != device {
		return nil, files.AccessDenied
	}
	policy := i.r.PolicyFor(device)
	rows, err := i.db.QueryContext(ctx, `SELECT paths.path FROM names JOIN paths ON paths.rowid=names.rowid
   WHERE names MATCH ? ORDER BY paths.path`, "\""+terms(query)+"\"")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []files.Entry{}
	folded := strings.ToLower(query)
	for rows.Next() {
		if i.lifetime.Err() != nil || i.ctx.Err() != nil || policy.Err() != nil {
			return nil, files.AccessDenied
		}
		var rel string
		if err := rows.Scan(&rel); err != nil {
			return nil, err
		}
		e, err := i.r.SearchHit(device, files.Path(i.share, rel))
		if err != nil {
			continue
		}
		if e.Name != path.Base(rel) || !strings.Contains(strings.ToLower(e.Name), folded) {
			i.r.Release(device, e.FileID)
			continue
		}
		out = append(out, e)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if policy.Err() != nil || i.lifetime.Err() != nil || i.ctx.Err() != nil || ctx.Err() != nil {
		return nil, files.AccessDenied
	}
	return out, nil
}
