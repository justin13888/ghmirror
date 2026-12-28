# 12. Acceptance criteria

Part of the [ghmirror specification](../spec.md); "section N" refers to the
file of that number in this directory.

Each has at least one test named `TestAcceptance_<ID>` (several packages may
each hold the part of a criterion they own); `mise run acceptance:check`
verifies the mapping, and that none of these tests skips itself
unconditionally.

| ID | Criterion |
|---|---|
| ReadOnly | A push and every non-upload-pack service are refused; no receive-pack code path exists |
| FilterNeverClones | A repository excluded by a glob, or not granted to the App, is never cloned |
| ForcePushArchived | After an upstream force-push the old tip is under `refs/ghmirror/archive/` and fetchable |
| DeletionArchived | After an upstream branch deletion the old tip is archived and fetchable |
| RefsAt | The ref map at an arbitrary past timestamp is exact |
| MaintenanceKeepsTips | Maintenance never removes an object that was a tip inside the retention window |
| RetentionPrunes | Past the window, superseded tips are gone, space is reclaimed, live history is identical |
| DiskGuard | Below `min_free` fetching pauses and serving continues; it resumes when space returns |
| TokenExpiry | Token expiry mid-run causes no failed sync |
| TokenNeverLeaks | The installation token appears in no log line, repository file or process argv |
| KillMidSync | A kill at each apply step and mid-fetch leaves repositories consistent; the next cycle recovers |
| SingleWriter | A second process cannot sync, maintain or prune |
| StateLoss | Deleting the state DB loses no repository and no history |
| ApiFailureNoOrphan | A failed or partial listing orphans nothing |
| AuthRequired | Without a session, a clone credential or a machine token nothing is readable |
| MachineToken | With an audience configured, an access token the provider made for it clones; one that is expired, for another audience, or revoked a minute ago does not, nor any the provider was not asked about within the last minute while it gives no answer |
| StrictProvider | With a client key a sign-in works at a provider that refuses a client secret, a request that was not pushed, a wrong `aud`, a reused `jti`, and a missing or wrong DPoP proof |
| GrowableVolume | Raising `persistence.size` asks for more storage on the same claim, which Helm never deletes |
| VolumeHandover | Upgrading an installation of chart 0.1.0 is refused before anything changes, until its StatefulSet is gone and its claim is marked to be kept |
| ReadmeOnly | A new user reaches a working mirror using only the README (against the fakes) |
