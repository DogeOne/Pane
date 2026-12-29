// Package version reports the build identity injected by the release linker.
package version

var Version = "dev"
var Commit = ""

func Format(name string) string {
	if Commit == "" {
		return name + " " + Version
	}
	return name + " " + Version + " (" + Commit + ")"
}
