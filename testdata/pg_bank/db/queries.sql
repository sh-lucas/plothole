-- name: InsertAccount :one
INSERT INTO account (status, balance) VALUES ('open', 0) RETURNING id;

-- name: GetAccount :one
SELECT id, status, balance, overdraft_allowed FROM account WHERE id = $1;

-- name: GetAccountForUpdate :one
SELECT id, status, balance, overdraft_allowed FROM account WHERE id = $1 FOR UPDATE;

-- name: InsertEntry :exec
INSERT INTO entry (account_id, amount) VALUES ($1, $2);

-- name: AddBalance :exec
UPDATE account SET balance = balance + $1 WHERE id = $2;

-- name: SetBalance :exec
UPDATE account SET balance = $1 WHERE id = $2;

-- name: SetStatus :exec
UPDATE account SET status = $1 WHERE id = $2;
