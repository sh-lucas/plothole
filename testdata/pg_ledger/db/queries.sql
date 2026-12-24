-- name: InsertAccount :one
INSERT INTO account (owner, kind, currency) VALUES ($1, $2, $3) RETURNING id;

-- name: InsertJournal :one
INSERT INTO journal (memo) VALUES ($1) RETURNING id;

-- name: InsertPosting :exec
INSERT INTO posting (journal_id, account_id, side, amount) VALUES ($1, $2, $3, $4);

-- name: RenameArchived :exec
UPDATE account SET owner = $1 WHERE id = $2 AND kind = 'archived';
