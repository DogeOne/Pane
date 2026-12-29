package version

import "testing"

func TestFormat(t *testing.T) {
	v, c := Version, Commit
	t.Cleanup(func() { Version, Commit = v, c })
	for _, tc := range []struct{ version, commit, want string }{
		{"dev", "", "pane dev"},
		{"1.0.0", "", "pane 1.0.0"},
		{"1.0.0", "abcdef0", "pane 1.0.0 (abcdef0)"},
	} {
		Version, Commit = tc.version, tc.commit
		if got := Format("pane"); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}
