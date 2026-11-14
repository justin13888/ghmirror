-- Operational state only (docs/spec.md section 6). Deleting the database
-- loses no history: discovery re-adopts repos/<id>.git on an empty one.
-- Timestamps are Unix seconds; NULL means "never".

CREATE TABLE repos (
    id              INTEGER PRIMARY KEY,           -- GitHub repository ID
    installation_id INTEGER NOT NULL,
    full_name       TEXT    NOT NULL,              -- owner/repo as GitHub spells it
    status          TEXT    NOT NULL CHECK (status IN
                        ('pending', 'ok', 'failing', 'orphaned', 'suspended', 'skipped', 'expired')),
    private         INTEGER NOT NULL DEFAULT 0 CHECK (private IN (0, 1)),
    archived        INTEGER NOT NULL DEFAULT 0 CHECK (archived IN (0, 1)),
    fork            INTEGER NOT NULL DEFAULT 0 CHECK (fork IN (0, 1)),
    missing_count   INTEGER NOT NULL DEFAULT 0,    -- consecutive complete listings without it
    orphaned_at     INTEGER,                       -- since when retention treats it as an orphan
    last_sync_at    INTEGER,
    last_success_at INTEGER,
    last_error      TEXT    NOT NULL DEFAULT '',
    fail_count      INTEGER NOT NULL DEFAULT 0,    -- consecutive failures, drives backoff
    next_attempt_at INTEGER,
    size_bytes      INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE INDEX repos_by_status ON repos (status, next_attempt_at);

-- Lower-cased names, current and historical. A name can belong to several
-- repositories over time; resolution prefers the current holder.
CREATE TABLE repo_names (
    name    TEXT    NOT NULL,
    repo_id INTEGER NOT NULL REFERENCES repos (id) ON DELETE CASCADE,
    current INTEGER NOT NULL CHECK (current IN (0, 1)),
    seen_at INTEGER NOT NULL,
    PRIMARY KEY (name, repo_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX repo_names_by_repo ON repo_names (repo_id);
