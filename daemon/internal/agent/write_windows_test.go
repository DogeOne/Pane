package agent

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"pane/daemon/internal/idempotency"
)

func testWrite(agent string) Write {
	w := Write{Session: Session{
		Target:  Target{Agent: agent, AgentInstance: "instance", Workspace: `D:\project`, SessionID: "original", TurnID: "active"},
		Project: "project", Name: "same name",
	}, Arguments: Arguments{Text: "example"}}
	if agent == Codex {
		w.Arguments.ExpectedTurnID = "active"
	}
	return w
}

func bind(t *testing.T, w Write, op string, ref *idempotency.ApprovalTarget) idempotency.Binding {
	t.Helper()
	d, err := w.Body(ref).Digest(op)
	if err != nil {
		t.Fatal(err)
	}
	return idempotency.Binding{DeviceID: "phone", IdempotencyKey: "key", IssuedAt: time.Now().UTC().Format(time.RFC3339Nano),
		TTLSeconds: 120, OpType: op, PayloadDigest: d, ApprovalRef: ref}
}

func ledger(t *testing.T) *idempotency.Ledger {
	t.Helper()
	l, err := idempotency.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

type fakeDesktop struct {
	Source       string
	Target       Target
	Capabilities Capabilities
	inspections  int
	inspectErr   error
	submitted    []submission
	verified     bool
	outcome      idempotency.State
}

func (f *fakeDesktop) Support() (string, Capabilities) {
	return f.Source, f.Capabilities
}
func (f *fakeDesktop) Inspect(context.Context, Target, string) (Target, error) {
	f.inspections++
	return f.Target, f.inspectErr
}
func (f *fakeDesktop) CheckApproval(_ context.Context, ref idempotency.ApprovalTarget) (idempotency.ApprovalTarget, bool, bool, error) {
	return ref, true, f.verified, nil
}
func (f *fakeDesktop) SubmitIfCurrent(_ context.Context, s submission) (idempotency.State, error) {
	if f.Target != s.Target {
		return idempotency.Failed, errors.New("target changed")
	}
	f.submitted = append(f.submitted, s)
	return f.outcome, nil
}
func fixture(w Write) (*adapter, *fakeDesktop) {
	source := "app-server"
	if w.Session.Target.Agent == Antigravity {
		source = "agentapi"
	}
	f := &fakeDesktop{Source: source, Target: w.Session.Target, Capabilities: Capabilities{
		ContinueSession: NativeApp, CreateTask: NativeApp, Approval: NativeApp,
	}, outcome: idempotency.Succeeded}
	return &adapter{name: w.Session.Target.Agent, live: f}, f
}

func requireFallback(t *testing.T, err error) {
	t.Helper()
	var f *Fallback
	if !errors.As(err, &f) || f.Project != "project" || f.SessionName != "same name" ||
		f.OfficialGuide == "" || f.Alternative != RemoteDesktop || f.Reason == "" {
		t.Fatalf("%#v", err)
	}
}

func TestCLIsNeverAuthorizeWrites(t *testing.T) {
	l := ledger(t)
	for name, a := range map[string]Adapter{Codex: NewCodex(nil), Antigravity: NewAntigravity(nil)} {
		w := testWrite(name)
		_, err := a.Write(t.Context(), l, "phone", bind(t, w, "send_message", nil), w)
		requireFallback(t, err)
	}
}

func TestOriginalSessionGuard(t *testing.T) {
	l := ledger(t)
	for _, mutate := range []func(*Write, *fakeDesktop){
		func(w *Write, f *fakeDesktop) { f.Target.AgentInstance = "other" },
		func(w *Write, f *fakeDesktop) { f.Target.SessionID = "sameTitleOtherID" },
		func(w *Write, f *fakeDesktop) { f.Target.Workspace = `D:\other` },
		func(w *Write, f *fakeDesktop) { f.Target.TurnID = "next" },
		func(w *Write, f *fakeDesktop) { w.Session.Target.SessionID = ""; f.Target = w.Session.Target },
		func(w *Write, f *fakeDesktop) {
			w.Session.Target.TurnID = ""
			w.Arguments.ExpectedTurnID = ""
			f.Target = w.Session.Target
		},
		func(w *Write, f *fakeDesktop) { w.Session.Target.Workspace = ""; f.Target = w.Session.Target },
		func(w *Write, f *fakeDesktop) { w.Arguments.ExpectedTurnID = "" },
		func(w *Write, f *fakeDesktop) { w.Arguments.ExpectedTurnID = "next" },
		func(w *Write, f *fakeDesktop) { f.Source = "private_database" },
		func(w *Write, f *fakeDesktop) { f.inspectErr = errors.New("unknown") },
		func(w *Write, f *fakeDesktop) { f.Capabilities.ContinueSession = OfficialEntry },
		func(w *Write, f *fakeDesktop) { f.Capabilities.ContinueSession = Unverified },
	} {
		w := testWrite(Codex)
		a, f := fixture(w)
		mutate(&w, f)
		_, err := a.Write(t.Context(), l, "phone", bind(t, w, "send_message", nil), w)
		requireFallback(t, err)
		if len(f.submitted) != 0 {
			t.Fatal("unverified operation")
		}
	}
}

func TestCodexSteerAndIdempotency(t *testing.T) {
	l := ledger(t)
	w := testWrite(Codex)
	a, f := fixture(w)
	b := bind(t, w, "send_message", nil)
	for range 2 {
		r, err := a.Write(t.Context(), l, "phone", b, w)
		if err != nil || r.State != idempotency.Succeeded {
			t.Fatal(r, err)
		}
	}
	w.Arguments.Text = "changed"
	if _, err := a.Write(t.Context(), l, "phone", b, w); err == nil {
		t.Fatal("stale digest")
	}
	if _, err := a.Write(t.Context(), l, "phone", bind(t, w, "send_message", nil), w); err == nil {
		t.Fatal("key conflict")
	}
	if len(f.submitted) != 1 || f.submitted[0].Method != "turn/steer" ||
		f.submitted[0].Target.SessionID != "original" || f.submitted[0].Arguments.ExpectedTurnID != "active" {
		t.Fatal(f.submitted)
	}
}

func TestReceiptBeforeLiveTurn(t *testing.T) {
	for _, state := range []idempotency.State{idempotency.Succeeded, idempotency.Uncertain} {
		t.Run(string(state), func(t *testing.T) {
			l := ledger(t)
			w := testWrite(Codex)
			a, f := fixture(w)
			f.outcome = state
			b := bind(t, w, "send_message", nil)
			first, err := a.Write(t.Context(), l, "phone", b, w)
			var wantErr error
			if state == idempotency.Uncertain {
				wantErr = idempotency.ErrUnproven
			}
			if !errors.Is(err, wantErr) || first.State != state {
				t.Fatal(first, err)
			}
			f.Target.TurnID = "next"
			retry, err := a.Write(t.Context(), l, "phone", b, w)
			if err != nil || retry != first {
				t.Fatal(retry, err)
			}

			requireCode := func(b idempotency.Binding, w Write, want string) {
				t.Helper()
				var rejected *idempotency.Rejection
				r, err := a.Write(t.Context(), l, "phone", b, w)
				if !errors.As(err, &rejected) || rejected.Code != want || r != (idempotency.Record{}) {
					t.Fatal(r, err)
				}
			}
			changed := w
			changed.Arguments.Text = "changed"
			requireCode(b, changed, "idempotency_conflict")
			requireCode(bind(t, changed, "send_message", nil), changed, "idempotency_conflict")
			expired := b
			expired.IssuedAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
			requireCode(expired, w, "expired")
			f.Capabilities.ContinueSession = Unverified
			_, err = a.Write(t.Context(), l, "phone", b, w)
			requireFallback(t, err)
			f.Capabilities.ContinueSession = NativeApp
			if f.inspections != 1 || len(f.submitted) != 1 {
				t.Fatal("retry reached desktop", f.inspections, f.submitted)
			}
			b.IdempotencyKey = "fresh"
			_, err = a.Write(t.Context(), l, "phone", b, w)
			requireFallback(t, err)
			if f.inspections != 2 || len(f.submitted) != 1 {
				t.Fatal("fresh stale target accepted", f.inspections, f.submitted)
			}
		})
	}
}

func TestSidecarNeverSubstitutesCreate(t *testing.T) {
	l := ledger(t)
	w := testWrite(Antigravity)
	a, f := fixture(w)
	b := bind(t, w, "send_message", nil)
	f.Source = "acp"
	_, err := a.Write(t.Context(), l, "phone", b, w)
	requireFallback(t, err)
	f.Source = "agentapi"
	_, err = a.Write(t.Context(), l, "phone", bind(t, w, "create_task", nil), w)
	requireFallback(t, err)
	f.outcome = idempotency.Uncertain
	r, err := a.Write(t.Context(), l, "phone", b, w)
	if r.State != idempotency.Uncertain || !errors.Is(err, idempotency.ErrUnproven) {
		t.Fatal(r, err)
	}
	r, err = a.Write(t.Context(), l, "phone", b, w)
	if err != nil || r.State != idempotency.Uncertain || len(f.submitted) != 1 || f.submitted[0].Method != "send-message" {
		t.Fatal(f.submitted, err)
	}

	w.Session.Target.SessionID = ""
	w.Session.Target.TurnID = ""
	f.Target = w.Session.Target
	_, err = a.Write(t.Context(), l, "phone", bind(t, w, "send_message", nil), w)
	requireFallback(t, err)
	b = bind(t, w, "create_task", nil)
	b.IdempotencyKey = "explicit"
	f.outcome = idempotency.Succeeded
	r, err = a.Write(t.Context(), l, "phone", b, w)
	if err != nil || r.State != idempotency.Succeeded || len(f.submitted) != 2 || f.submitted[1].Method != "new-conversation" {
		t.Fatal(r, err)
	}
}

func TestApprovalClaimAndVerification(t *testing.T) {
	l := ledger(t)
	w := testWrite(Codex)
	w.Arguments = Arguments{}
	a, f := fixture(w)
	ref := &idempotency.ApprovalTarget{AgentInstance: "instance", SessionID: "original", TurnID: "stale", ApprovalID: "approval", Version: 1,
		ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)}
	_, err := a.Write(t.Context(), l, "phone", bind(t, w, "approve", ref), w)
	requireFallback(t, err)
	ref.TurnID = "active"
	b := bind(t, w, "approve", ref)
	if _, err = a.Write(t.Context(), l, "phone", b, w); err == nil {
		t.Fatal("verification missing")
	}
	f.verified = true
	if _, err = a.Write(t.Context(), l, "phone", b, w); err != nil {
		t.Fatal(err)
	}
	b = bind(t, w, "deny", ref)
	b.IdempotencyKey = "second"
	if _, err = a.Write(t.Context(), l, "phone", b, w); err == nil || len(f.submitted) != 1 {
		t.Fatal("approval replay")
	}
}
