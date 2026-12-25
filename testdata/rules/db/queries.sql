-- name: CreateJob :exec
INSERT INTO job (status) VALUES ('open');
-- name: GetJob :one
SELECT status FROM job WHERE id = ?;
-- name: SetStatus :exec
UPDATE job SET status = ? WHERE id = ?;
-- name: SetFlag :exec
UPDATE job SET flag = 1 WHERE id = ?;
-- name: Pay :execrows
UPDATE job SET status = 'paid' WHERE id = ? AND CASE WHEN status = 'done' AND flag = 0 THEN 1 ELSE 0 END = 1;
-- name: Reopen :exec
UPDATE job SET status = 'open' WHERE id IN (sqlc.slice('ids')) AND status = 'done';
-- name: AddMember :exec
INSERT INTO member (org_id, user_id, role) VALUES (?, ?, 'a');
-- name: DropMember :exec
DELETE FROM member WHERE org_id = ? AND user_id = ?;
