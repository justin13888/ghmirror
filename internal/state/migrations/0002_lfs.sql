-- Git LFS objects (docs/spec/06-state.md). Like the rest of this database,
-- it can be rebuilt: the pointers from the mirrors, the objects from the LFS
-- directory.

-- One row per object that is stored, whoever references it.
CREATE TABLE lfs_objects (
    oid       TEXT    NOT NULL PRIMARY KEY,        -- SHA-256, lower-case hex
    size      INTEGER NOT NULL,
    stored_at INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

-- The objects each repository's live and archived history points to. The
-- size is part of the key because it is a claim of the pointer file: a wrong
-- one must not hide the right one.
CREATE TABLE lfs_refs (
    repo_id         INTEGER NOT NULL REFERENCES repos (id) ON DELETE CASCADE,
    oid             TEXT    NOT NULL,
    size            INTEGER NOT NULL,
    -- Why it is not stored; without meaning once it is.
    problem         TEXT    NOT NULL DEFAULT 'pending' CHECK (problem IN
                        ('pending', 'too_large', 'budget', 'disk', 'error')),
    last_error      TEXT    NOT NULL DEFAULT '',
    fail_count      INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER,
    PRIMARY KEY (repo_id, oid, size)
) STRICT, WITHOUT ROWID;

CREATE INDEX lfs_refs_by_object ON lfs_refs (oid);

-- How far each repository's history has been searched for pointers.
CREATE TABLE lfs_repos (
    repo_id         INTEGER PRIMARY KEY REFERENCES repos (id) ON DELETE CASCADE,
    tips            TEXT,                          -- searched up to these object IDs; NULL: never
    oldest_archive  INTEGER NOT NULL DEFAULT 0,    -- oldest archive timestamp then; 0: none
    last_error      TEXT    NOT NULL DEFAULT '',
    fail_count      INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER
) STRICT;
