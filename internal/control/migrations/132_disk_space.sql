-- What uses each server's disk space, from the console.
--
-- The agent walks each filesystem once a day (or when someone presses Scan)
-- and reports its largest folders and files (disk_space.report), and whether
-- it can walk them at all (disk_space.state). The console asks for a walk
-- now through disk_space.scan_id. disk_space_history keeps one row a day per
-- filesystem, the folders' sizes only, so the console can say what grew this
-- week; rows older than 35 days are removed as new ones arrive.
--
-- Only new tables: nothing to rewrite on a populated database, and an older
-- control plane does not know they exist.

CREATE TABLE IF NOT EXISTS disk_space (
    -- The name the agent reports under.
    hostname   TEXT PRIMARY KEY,
    report     JSONB,
    state      JSONB,
    scan_id    TEXT,
    scan_at    TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS disk_space_history (
    hostname   TEXT NOT NULL,
    mount      TEXT NOT NULL,
    -- The day of the walk, YYYY-MM-DD in UTC: storm has no date type.
    day        TEXT NOT NULL,
    scanned_at TIMESTAMPTZ NOT NULL,
    used       BIGINT NOT NULL,
    -- Each listed folder's size: {"/var": 123, ...}.
    dirs       JSONB NOT NULL,
    PRIMARY KEY (hostname, mount, day)
);
