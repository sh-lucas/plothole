-- name: CreateAccount :exec
INSERT INTO account (balance) VALUES (0);
-- name: AddBalance :exec
UPDATE account SET balance = balance + ? WHERE id = ?;
-- name: InsertEntry :exec
INSERT INTO entry (account_id, amount) VALUES (?, ?);
-- name: InsertReceipt :exec
INSERT INTO receipt (account_id) VALUES (?);
-- name: GetBalance :one
SELECT balance FROM account WHERE id = ?;
-- name: DropReceipts :exec
DELETE FROM receipt WHERE account_id = ?;
