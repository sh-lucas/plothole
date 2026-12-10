-- name: one_live_subscription_per_customer
-- A customer has at most one subscription that is not canceled.
SELECT c.id FROM customer c
WHERE (SELECT COUNT(*) FROM subscription s WHERE s.customer_id = c.id AND s.status <> 'canceled') > 1;

-- name: one_trial_per_customer
-- A customer gets at most one free trial.
SELECT c.id FROM customer c
WHERE (SELECT COUNT(*) FROM subscription s WHERE s.customer_id = c.id AND s.kind = 'trial') > 1;

-- name: active_paid_is_covered
-- An active subscription has a paid invoice for its current period.
SELECT s.id FROM subscription s
WHERE s.status = 'active'
  AND NOT EXISTS (
    SELECT 1 FROM invoice i
    WHERE i.subscription_id = s.id AND i.status = 'paid' AND i.period_end = s.period_end
  );

-- name: past_due_has_open_invoice
-- A past-due subscription has an open invoice for its current period.
SELECT s.id FROM subscription s
WHERE s.status = 'past_due'
  AND NOT EXISTS (
    SELECT 1 FROM invoice i
    WHERE i.subscription_id = s.id AND i.status = 'open' AND i.period_end = s.period_end
  );

-- name: canceled_has_no_open_invoice
-- Canceling voids every unpaid invoice.
SELECT s.id FROM subscription s
JOIN invoice i ON i.subscription_id = s.id
WHERE s.status = 'canceled' AND i.status = 'open';
