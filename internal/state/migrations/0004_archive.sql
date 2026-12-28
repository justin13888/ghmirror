-- Issues, pull requests and releases (docs/spec/13-archive.md). This is the
-- index; what they say is in files under archive/ in the data directory.

-- How far each kind has been read from upstream, per repository.
CREATE TABLE archive_syncs (
    repo_id      INTEGER NOT NULL REFERENCES repos (id) ON DELETE CASCADE,
    kind         TEXT    NOT NULL CHECK (kind IN ('issue', 'pull', 'release')),
    attempted_at INTEGER NOT NULL,
    synced_at    INTEGER,                          -- start of the last one that succeeded
    full_at      INTEGER,                          -- of the last one that read whole listings
    last_error   TEXT    NOT NULL DEFAULT '',
    PRIMARY KEY (repo_id, kind)
) STRICT, WITHOUT ROWID;

CREATE TABLE archive_items (
    repo_id         INTEGER NOT NULL REFERENCES repos (id) ON DELETE CASCADE,
    kind            TEXT    NOT NULL CHECK (kind IN ('issue', 'pull', 'release')),
    number          INTEGER NOT NULL,              -- of a release: its ID
    title           TEXT    NOT NULL,
    state           TEXT    NOT NULL,
    author          TEXT    NOT NULL,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,              -- as upstream says
    activity_at     INTEGER NOT NULL,              -- the newest time upstream gives anything in it
    fetched_at      INTEGER NOT NULL,
    comments        INTEGER NOT NULL,
    review_comments INTEGER NOT NULL,
    version         INTEGER NOT NULL,              -- the current one
    deleted_at      INTEGER,                       -- when it was found to be gone upstream
    PRIMARY KEY (repo_id, kind, number)
) STRICT, WITHOUT ROWID;

-- Every version kept of each, one file each.
CREATE TABLE archive_versions (
    repo_id       INTEGER NOT NULL,
    kind          TEXT    NOT NULL,
    number        INTEGER NOT NULL,
    version       INTEGER NOT NULL,
    taken_at      INTEGER NOT NULL,
    superseded_at INTEGER,                         -- NULL: the current one
    bytes         INTEGER NOT NULL,
    PRIMARY KEY (repo_id, kind, number, version),
    FOREIGN KEY (repo_id, kind, number) REFERENCES archive_items (repo_id, kind, number) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- The files of the releases, by the ID upstream gives them.
CREATE TABLE archive_assets (
    repo_id    INTEGER NOT NULL REFERENCES repos (id) ON DELETE CASCADE,
    id         INTEGER NOT NULL,
    release_id INTEGER NOT NULL,
    name       TEXT    NOT NULL,
    size       INTEGER NOT NULL,
    stored_at  INTEGER,                            -- NULL: not stored yet
    gone_at    INTEGER,                            -- when it was found to be gone upstream
    last_error TEXT    NOT NULL DEFAULT '',
    PRIMARY KEY (repo_id, id)
) STRICT, WITHOUT ROWID;

ALTER TABLE repo_usage ADD COLUMN archive_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE repo_usage ADD COLUMN archive_retained_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_samples ADD COLUMN archive_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_samples ADD COLUMN archive_retained_bytes INTEGER NOT NULL DEFAULT 0;
