-- name: InsertAccount :one
INSERT INTO account (status, balance) VALUES ('open', 0) RETURNING id;

-- name: GetAccount :one
SELECT id, status, balance FROM account WHERE id = ?;

-- name: InsertEntry :exec
INSERT INTO entry (account_id, amount) VALUES (?, ?);

-- name: AddBalance :exec
UPDATE account SET balance = balance + ? WHERE id = ?;

-- name: SetBalance :exec
UPDATE account SET balance = ? WHERE id = ?;

-- name: SetStatus :exec
UPDATE account SET status = ? WHERE id = ?;

-- name: InsertHold :exec
INSERT INTO hold (account_id, status) VALUES (?, 'active');

-- name: ReleaseHolds :exec
UPDATE hold SET status = 'released' WHERE account_id = ? AND status = 'active';
