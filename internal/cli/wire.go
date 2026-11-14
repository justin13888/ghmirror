//go:build unix

package cli

import "context"

// This file is the seam between this package and the packages `serve` and
// `check` are completed with (github, sched, retention, auth, web, githttp).
// Everything those need is on Components / CheckContext; everything they add
// goes through the two functions below.

// Names of the checks `check` runs that are filled in here.
const (
	// CheckApp: the App key signs a JWT GitHub accepts, and the report
	// lists what would be mirrored and what would be skipped.
	CheckApp = "github app"
	// CheckOIDC: the issuer's discovery document can be fetched and is
	// usable.
	CheckOIDC = "oidc"
)

// PublicListenerReadyCheck is the name the public HTTP server's readiness
// check is registered under (docs/spec.md section 8).
const PublicListenerReadyCheck = "public_listener"

// wireServe adds the services that complete `serve`. It runs after every
// component is built and the ops server is in the list, before anything
// starts. Order matters: services start in the order added and stop in
// reverse, so the public HTTP server, added last, stops accepting first.
//
//	c.AddWriter(Service{Name: "scheduler", Run: ...})  // writer only
//	c.AddWriter(Service{Name: "retention", Run: ...})  // writer only
//	c.Add(Service{Name: "http server", Start: listen, Run: serve})
//	c.Readiness.Register(PublicListenerReadyCheck, ...)
func wireServe(_ context.Context, _ *Components) error {
	return nil
}

// wireChecks returns the checks of `check` that need those packages, in
// report order; they run after the built-in ones and see the CheckContext
// those filled in. Until they exist the report says so instead of passing
// silently.
func wireChecks() []Check {
	pending := func(context.Context, *CheckContext) (string, error) {
		return "", Skip("not part of this build")
	}
	return []Check{
		{Name: CheckApp, Run: pending},
		{Name: CheckOIDC, Run: pending},
	}
}
