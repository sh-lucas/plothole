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
-- name: CreateTicket :exec
INSERT INTO ticket (code, status) VALUES (?, 'new');
-- name: CreateLine :exec
INSERT INTO line (code) VALUES (?);
-- name: GetTicket :one
SELECT status FROM ticket WHERE code = ?;
-- name: SetTicket :exec
UPDATE ticket SET status = ? WHERE code = ?;
