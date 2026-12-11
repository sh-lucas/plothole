-- name: one_accepted_offer_per_job
-- A job is done by one worker: at most one of its offers is accepted.
SELECT o.job_id FROM offer o WHERE o.status = 'accepted' GROUP BY o.job_id HAVING count(*) > 1;

-- name: only_staff_pays
-- Payments are made by staff, never by a worker.
SELECT e.id FROM job_event e WHERE e.status = 'paid' AND e.actor_kind <> 'staff';

-- name: paid_after_done
-- A job is paid only once it is done (transition invariant).
SELECT j.id FROM job j JOIN pre.job p ON p.id = j.id
WHERE j.status = 'paid' AND p.status NOT IN ('done', 'paid');
