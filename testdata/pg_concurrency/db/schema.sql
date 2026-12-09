-- Domain 1: On-call doctors (write skew)
CREATE TABLE doctor (
  id BIGSERIAL PRIMARY KEY,
  name TEXT NOT NULL,
  on_call BOOLEAN NOT NULL DEFAULT TRUE
);

-- Domain 2: Job queue (FOR UPDATE SKIP LOCKED)
CREATE TABLE job (
  id BIGSERIAL PRIMARY KEY,
  status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'done')),
  attempts INT NOT NULL DEFAULT 0,
  max_attempts INT NOT NULL DEFAULT 1
);

CREATE TABLE job_run (
  id BIGSERIAL PRIMARY KEY,
  job_id BIGINT NOT NULL REFERENCES job(id)
);

-- Domain 3: Multi-entity double-entry wallet transfer
CREATE TABLE wallet (
  id BIGSERIAL PRIMARY KEY,
  balance INT NOT NULL DEFAULT 10 CHECK (balance >= 0)
);
