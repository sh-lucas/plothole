-- name: at_least_one_doctor_on_call
-- If any doctors exist, at least one must remain on call.
SELECT 1 WHERE EXISTS (SELECT 1 FROM doctor)
  AND NOT EXISTS (SELECT 1 FROM doctor WHERE on_call = TRUE);

-- name: job_not_overclaimed
-- A job must never have more job_run rows than its max_attempts.
SELECT j.id FROM job j
WHERE (SELECT COUNT(*) FROM job_run r WHERE r.job_id = j.id) > j.max_attempts;

-- name: conservation_of_money
-- Any wallet operation that preserves wallet count must conserve the sum of balances.
SELECT 1
FROM (SELECT COUNT(*) AS cnt, COALESCE(SUM(balance), 0) AS total FROM wallet) s,
     (SELECT COUNT(*) AS cnt, COALESCE(SUM(balance), 0) AS total FROM pre.wallet) p
WHERE p.cnt > 0 AND s.cnt = p.cnt AND s.total <> p.total;
