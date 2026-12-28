-- What the mirrors take on disk, measured in the background
-- (docs/spec/06-state.md). Like the rest of this database it can be rebuilt,
-- except for the samples of days gone by.

-- Whether only archived history references the object, as last measured.
ALTER TABLE lfs_refs ADD COLUMN retained INTEGER NOT NULL DEFAULT 0 CHECK (retained IN (0, 1));

-- The last measurement of each repository.
CREATE TABLE repo_usage (
    repo_id            INTEGER PRIMARY KEY REFERENCES repos (id) ON DELETE CASCADE,
    measured_at        INTEGER NOT NULL,
    measured_key       TEXT    NOT NULL,           -- the refs and LFS objects it was made of
    disk_bytes         INTEGER NOT NULL,           -- the whole directory
    live_bytes         INTEGER NOT NULL,           -- objects the live refs reach
    retained_bytes     INTEGER NOT NULL,           -- objects only archive refs reach
    snapshots          INTEGER NOT NULL,           -- length of the snapshot log
    unattributed       INTEGER NOT NULL CHECK (unattributed IN (0, 1)),
    -- Stored LFS objects it references; shared: another repository does too.
    lfs_bytes          INTEGER NOT NULL DEFAULT 0,
    lfs_shared_bytes   INTEGER NOT NULL DEFAULT 0,
    lfs_retained_bytes INTEGER NOT NULL DEFAULT 0
) STRICT;

-- Its newest snapshots. "Own" is what is freed when the snapshot alone
-- expires.
CREATE TABLE repo_snapshots (
    repo_id       INTEGER NOT NULL REFERENCES repos (id) ON DELETE CASCADE,
    taken_at      INTEGER NOT NULL,
    expired       INTEGER NOT NULL CHECK (expired IN (0, 1)),
    git_bytes     INTEGER NOT NULL,
    git_own_bytes INTEGER NOT NULL,
    lfs_bytes     INTEGER NOT NULL,
    lfs_own_bytes INTEGER NOT NULL,
    archived_at   INTEGER,                         -- of the first archive ref it needs; NULL: none
    PRIMARY KEY (repo_id, taken_at)
) STRICT, WITHOUT ROWID;

-- One row a day, the last figures of that day, for everything ('all', ''),
-- each organisation ('org', lower-cased owner) and each repository ('repo',
-- ID). A stored LFS object counts once in each row.
CREATE TABLE usage_samples (
    scope              TEXT    NOT NULL CHECK (scope IN ('all', 'org', 'repo')),
    key                TEXT    NOT NULL,
    day                INTEGER NOT NULL,           -- days since 1970, UTC
    repos              INTEGER NOT NULL,
    git_live_bytes     INTEGER NOT NULL,
    git_retained_bytes INTEGER NOT NULL,
    git_other_bytes    INTEGER NOT NULL,
    lfs_bytes          INTEGER NOT NULL,
    lfs_retained_bytes INTEGER NOT NULL,
    PRIMARY KEY (scope, key, day)
) STRICT, WITHOUT ROWID;

CREATE INDEX usage_samples_by_day ON usage_samples (scope, day);
