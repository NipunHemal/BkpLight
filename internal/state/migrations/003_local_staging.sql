CREATE TABLE runs_v3 (
  id TEXT PRIMARY KEY, job_revision_id TEXT NOT NULL REFERENCES job_revisions(id),
  request_id TEXT NOT NULL UNIQUE, payload_hash TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('queued','preflight','dumping','delivering','succeeded','degraded','failed','cancelled','interrupted','staged')),
  version INTEGER NOT NULL CHECK(version>=1), started_at INTEGER NOT NULL,
  finished_at INTEGER, error_code TEXT NOT NULL DEFAULT ''
);
INSERT INTO runs_v3 SELECT id,job_revision_id,request_id,payload_hash,state,version,started_at,finished_at,error_code FROM runs;
DROP TABLE runs;
ALTER TABLE runs_v3 RENAME TO runs;
CREATE INDEX runs_history ON runs(started_at DESC,id DESC);
