CREATE TABLE aaa_worker_management (
    worker_id TEXT PRIMARY KEY REFERENCES aaa_workers(id),
    status BLOB NOT NULL,
    sequence INTEGER NOT NULL,
    request_hash TEXT NOT NULL,
    response BLOB NOT NULL
) STRICT;

CREATE TABLE aaa_worker_management_pairs (
    worker_id TEXT PRIMARY KEY REFERENCES aaa_workers(id),
    hook TEXT NOT NULL,
    version TEXT NOT NULL,
    digest TEXT NOT NULL
) STRICT;
