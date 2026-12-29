package desktop

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/files"
)

func TestStartupRecoveryBridge(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	c := launch(t, dir)
	check(t, c.AddShare("parent", root, files.Permissions{Stat: true, Download: true}))
	for _, name := range []string{"child", "other"} {
		path := filepath.Join(root, name)
		check(t, os.Mkdir(path, 0700))
		check(t, c.AddShare(name, path, files.Permissions{Stat: true}))
	}
	check(t, c.Close())
	for _, name := range []string{"child", "other"} {
		path := filepath.Join(root, name)
		check(t, os.Rename(path, path+".missing"))
	}
	c = launch(t, dir)
	requestStartup := func(r request) startupReport {
		t.Helper()
		result, err := c.handle(r)
		check(t, err)
		return result.(startupReport)
	}
	report := requestStartup(request{Method: "startup.status"})
	if report.Running || c.host != nil || c.client != nil || len(report.Unavailable) != 2 || report.Review == "" {
		t.Fatal("started normal services before recovery")
	}
	if issue := report.Unavailable[0]; issue.ShareID != "child" || issue.Path != filepath.Join(root, "child") || issue.ParentShareID != "parent" || issue.Reason != "missing" {
		t.Fatal("incomplete local recovery information")
	}
	raw, err := json.Marshal(report)
	check(t, err)
	for _, secret := range []string{`"grant"`, `"root"`, `"fileId"`, `"approval"`} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatal("private approval details sent to WebView")
		}
	}
	for _, r := range []request{
		{Method: "startup.forget", Target: "child"},
		{Method: "startup.forget", Digest: report.Review, Target: "parent"},
		{Method: "remoteControl.stop"}, {Method: "update.status"}, {Method: "status"}, {Method: "invite"},
	} {
		if _, err = c.handle(r); err == nil {
			t.Fatal("unexpected offline action", r.Method)
		}
	}
	stale := request{Method: "startup.forget", Digest: report.Review, Target: "other"}
	report = requestStartup(request{Method: "startup.forget", Digest: report.Review, Target: "child"})
	if report.Running || len(report.Unavailable) != 1 || report.Unavailable[0].ShareID != "other" {
		t.Fatal("remaining unavailable root did not block startup")
	}
	if _, err = c.handle(stale); err == nil {
		t.Fatal("old review accepted")
	}
	if client, e := admin.Dial(dir); e == nil {
		client.Close()
		t.Fatal("admin available before recovery")
	}
	other := filepath.Join(root, "other")
	check(t, os.Rename(other+".missing", other))
	if _, err = c.handle(request{Method: "startup.forget", Digest: report.Review, Target: "other"}); err == nil {
		t.Fatal("forgot a recovered share")
	}
	report = requestStartup(request{Method: "startup.retry"})
	if !report.Running || len(report.Unavailable) != 0 {
		t.Fatal("failed to revalidate")
	}
	status, err := c.Status()
	check(t, err)
	if status.ActiveShares != 2 {
		t.Fatal("wrong shares after recovery")
	}
	if _, err = c.handle(stale); err == nil {
		t.Fatal("offline action available online")
	}
	for _, label := range []string{"重试启动", "Retry startup", "移除失效共享", "Forget unavailable share", "parentWarning", "startup.forget", "root_replaced"} {
		if !strings.Contains(page("test", true), label) {
			t.Error("missing recovery UI", label)
		}
	}
}

func TestRetryActivation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		check(t, retryActivation(time.Now().Add(time.Second), func() bool {
			attempts++
			return attempts == 3
		}))
		if attempts != 3 {
			t.Fatal("did not retry a transient failure")
		}
		deadline := time.Now().Add(250 * time.Millisecond)
		err := retryActivation(deadline, func() bool { return false })
		var failure *ActivationError
		if !errors.As(err, &failure) || !time.Now().Equal(deadline) {
			t.Fatal("activation did not observe deadline", err)
		}
	})
}
