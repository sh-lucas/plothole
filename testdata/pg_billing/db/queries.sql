-- name: CreateCustomer :one
INSERT INTO customer DEFAULT VALUES RETURNING id;

-- name: LockCustomer :one
SELECT id FROM customer WHERE id = $1 FOR UPDATE;

-- name: CountLiveSubscriptions :one
SELECT COUNT(*) FROM subscription WHERE customer_id = $1 AND status <> 'canceled';

-- name: CountTrials :one
SELECT COUNT(*) FROM subscription WHERE customer_id = $1 AND kind = 'trial';

-- name: CreateSubscription :one
INSERT INTO subscription (customer_id, kind, status, period_end)
VALUES ($1, $2, $3, $4) RETURNING id;

-- name: GetSubscriptionForUpdate :one
SELECT * FROM subscription WHERE id = $1 FOR UPDATE;

-- name: SetSubscriptionStatus :exec
UPDATE subscription SET status = $2 WHERE id = $1;

-- name: AdvancePeriod :exec
UPDATE subscription SET status = $2, period_end = $3 WHERE id = $1;

-- name: CreateInvoice :one
INSERT INTO invoice (subscription_id, status, period_end)
VALUES ($1, $2, $3) RETURNING id;

-- name: GetInvoiceForUpdate :one
SELECT * FROM invoice WHERE id = $1 FOR UPDATE;

-- name: SetInvoiceStatus :exec
UPDATE invoice SET status = $2 WHERE id = $1;

-- name: VoidOpenInvoices :exec
UPDATE invoice SET status = 'void' WHERE subscription_id = $1 AND status = 'open';

-- name: HasPaidInvoiceFor :one
SELECT EXISTS (
  SELECT 1 FROM invoice WHERE subscription_id = $1 AND status = 'paid' AND period_end = $2
);
