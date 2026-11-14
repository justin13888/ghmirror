package version

import (
	"runtime/debug"
	"testing"
)

func TestResolve(t *testing.T) {
	withRev := func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "abc123"}}}, true
	}
	noRev := func() (*debug.BuildInfo, bool) { return &debug.BuildInfo{}, true }
	none := func() (*debug.BuildInfo, bool) { return nil, false }

	tests := []struct {
		name    string
		release string
		read    func() (*debug.BuildInfo, bool)
		want    string
	}{
		{"release wins", "v1.2.3", withRev, "v1.2.3"},
		{"vcs revision", "", withRev, "dev-abc123"},
		{"no revision", "", noRev, "dev"},
		{"no build info", "", none, "dev"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolve(tt.release, tt.read); got != tt.want {
				t.Errorf("resolve() = %q, want %q", got, tt.want)
			}
		})
	}
	if String() == "" {
		t.Error("String() is empty")
	}
}
