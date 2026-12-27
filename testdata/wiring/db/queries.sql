-- name: InsertItem :exec
INSERT INTO item (status, qty) VALUES ('open', ?);
-- name: SetDone :execrows
UPDATE item SET status='done' WHERE id = ?;
