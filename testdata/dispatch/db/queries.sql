-- name: GetJob :one
SELECT id, status FROM job WHERE id = ?;

-- name: SetJobStatus :exec
UPDATE job SET status = ? WHERE id = ?;

-- name: NextWorker :one
-- The worker with the fewest offers for this job, lowest id first.
SELECT w.id FROM worker w
LEFT JOIN offer o ON o.worker_id = w.id AND o.job_id = ?
GROUP BY w.id
ORDER BY count(o.id), w.id
LIMIT 1;

-- name: CreateOffer :one
INSERT INTO offer (job_id, worker_id, status) VALUES (?, ?, 'pending') RETURNING id;

-- name: GetOffer :one
SELECT id, job_id, worker_id, status FROM offer WHERE id = ? AND job_id = ? AND worker_id = ?;

-- name: SetOfferStatus :exec
UPDATE offer SET status = ? WHERE id = ?;

-- name: ExpirePendingOffers :execrows
UPDATE offer SET status = 'expired' WHERE status = 'pending';

-- name: ReopenOfferedJobs :exec
UPDATE job SET status = 'open'
WHERE status = 'offered' AND NOT EXISTS (
  SELECT 1 FROM offer o WHERE o.job_id = job.id AND o.status = 'pending'
);

-- name: LogEvent :exec
INSERT INTO job_event (job_id, status, actor_kind, actor_id) VALUES (?, ?, ?, ?);
