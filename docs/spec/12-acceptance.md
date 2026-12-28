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
| LFSOptIn | Unless turned on, no LFS object is asked for and the LFS endpoints are refused like any other service |
| LFSMirrored | Every LFS object that live or archived history references is fetched, checked and stored once, and a clone from the mirror gets its files |
| LFSScoped | A repository's LFS endpoints serve the objects that repository references, to whoever may clone it, and no others; nothing can be uploaded |
| LFSLimits | An object over the limit on one, over the limit on all, or for which the volume has no room waits; nothing stored is evicted and git goes on |
| LFSFailureIsolated | A missing, damaged or undeliverable LFS object, or an outage of the LFS API, fails no git sync, is reported, and is retried |
| LFSRetention | An LFS object is removed when retention has removed the last history that references it, and not before |
| StorageUsage | Live, retained and LFS bytes, and what each snapshot references and alone holds, agree with files of known size; a stored LFS object counts once in every total |
| StorageFreed | When a snapshot expires, retention frees what the snapshot was said to hold alone |
| StoragePages | The storage pages show these figures by organisation, repository and snapshot in script-free charts with a table each, and say what has not been measured |
| ArchiveOptIn | Unless turned on, no issue, pull request or release is asked for, no permission is needed for them and no page shows any |
| ArchiveMirrored | Each kind that is on is stored with its discussion and assets, edits to an issue or a comment and deletions are picked up, and nothing unchanged gets a new version |
| ArchiveRetention | A replaced version, a deleted item and a removed asset are kept for the retention window and removed after it; what upstream still has stays |
| ArchiveFailureIsolated | A failing or refused issue, release, asset or listing fails no git sync, deletes nothing, is reported, and is retried |
| ArchivePages | Signed-in readers see lists, discussions, older versions and assets in script-free pages; without a session nothing is answered, and an asset is only ever a download |
| ReadmeOnly | A new user reaches a working mirror using only the README (against the fakes) |
