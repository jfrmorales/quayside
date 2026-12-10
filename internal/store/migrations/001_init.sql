CREATE TABLE deploys (
    id          INTEGER PRIMARY KEY,
    project     TEXT NOT NULL,
    sha         TEXT NOT NULL,
    prev_sha    TEXT NOT NULL DEFAULT '',
    "trigger"   TEXT NOT NULL,
    started_at  TEXT NOT NULL,
    finished_at TEXT,
    result      TEXT NOT NULL CHECK (result IN ('running','succeeded','warning','failed','aborted','rejected')),
    failed_step TEXT,
    message     TEXT,
    log_path    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX deploys_project_id ON deploys (project, id DESC);

CREATE TABLE projects (
    name          TEXT PRIMARY KEY,
    current_sha   TEXT NOT NULL DEFAULT '',
    last_good_sha TEXT NOT NULL DEFAULT '',
    hold          BOOLEAN NOT NULL DEFAULT 0,
    hold_sha      TEXT,
    hold_since    TEXT,
    updated_at    TEXT NOT NULL
);
