-- name: AddDoctor :one
INSERT INTO doctor (name, on_call) VALUES ($1, TRUE) RETURNING id;

-- name: CountOnCallDoctors :one
SELECT COUNT(*) FROM doctor WHERE on_call = TRUE;

-- name: SetDoctorOffCall :exec
UPDATE doctor SET on_call = FALSE WHERE id = $1 AND on_call = TRUE;

-- name: EnqueueJob :one
INSERT INTO job (status, attempts, max_attempts) VALUES ('queued', 0, 1) RETURNING id;

-- name: PickQueuedJobUnsafe :one
SELECT id FROM job WHERE status = 'queued' ORDER BY id LIMIT 1;

-- name: MarkJobRunning :exec
UPDATE job SET status = 'running', attempts = attempts + 1 WHERE id = $1;

-- name: ClaimJobSkipLocked :one
WITH next_job AS (
  SELECT id FROM job WHERE status = 'queued' ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED
)
UPDATE job SET status = 'running', attempts = attempts + 1
FROM next_job
WHERE job.id = next_job.id
RETURNING job.id;

-- name: InsertJobRun :exec
INSERT INTO job_run (job_id) VALUES ($1);

-- name: CreateWallet :one
INSERT INTO wallet (balance) VALUES (10) RETURNING id;

-- name: GetWallet :one
SELECT id, balance FROM wallet WHERE id = $1;

-- name: GetWalletForUpdate :one
SELECT id, balance FROM wallet WHERE id = $1 FOR UPDATE;

-- name: SetWalletBalance :exec
UPDATE wallet SET balance = $1 WHERE id = $2;
