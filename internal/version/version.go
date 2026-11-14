// Package version reports the build version of the ghmirror binary.
package version

import "runtime/debug"

// Version is set at release time with -ldflags "-X .../internal/version.Version=vX.Y.Z".
var Version = ""

// String returns the release version, or the VCS revision of a development
// build, or "dev" when neither is known.
func String() string {
	return resolve(Version, debug.ReadBuildInfo)
}

func resolve(release string, read func() (*debug.BuildInfo, bool)) string {
	if release != "" {
		return release
	}
	info, ok := read()
	if !ok {
		return "dev"
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" && s.Value != "" {
			return "dev-" + s.Value
		}
	}
	return "dev"
}
