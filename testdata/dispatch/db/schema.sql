CREATE TABLE worker (
  id   INTEGER PRIMARY KEY,
  name TEXT NOT NULL
) STRICT;

CREATE TABLE job (
  id     INTEGER PRIMARY KEY,
  status TEXT NOT NULL CHECK (status IN ('open', 'offered', 'assigned', 'started', 'done', 'paid'))
) STRICT;

CREATE TABLE offer (
  id        INTEGER PRIMARY KEY,
  job_id    INTEGER NOT NULL REFERENCES job(id),
  worker_id INTEGER NOT NULL REFERENCES worker(id),
  status    TEXT NOT NULL CHECK (status IN ('pending', 'accepted', 'declined', 'expired'))
) STRICT;

CREATE TABLE job_event (
  id         INTEGER PRIMARY KEY,
  job_id     INTEGER NOT NULL REFERENCES job(id),
  status     TEXT NOT NULL,
  actor_kind TEXT NOT NULL CHECK (actor_kind IN ('staff', 'worker')),
  actor_id   INTEGER NOT NULL
) STRICT;
