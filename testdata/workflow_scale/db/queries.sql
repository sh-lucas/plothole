-- name: CreateTicket :one
INSERT INTO ticket (status, checked, editado_em) VALUES ('draft', 0, ?) RETURNING id;

-- name: GetTicket :one
SELECT id, status, checked, editado_em FROM ticket WHERE id = ?;

-- name: SetTicketStatus :exec
UPDATE ticket SET status = ?, editado_em = ? WHERE id = ?;

-- name: SetTicketChecked :exec
UPDATE ticket SET checked = 1, editado_em = ? WHERE id = ?;

-- name: DeleteTicket :exec
DELETE FROM ticket WHERE id = ?;

-- name: InsertAssignment :one
INSERT INTO assignment (ticket_id, status, expires_at) VALUES (?, 'active', ?) RETURNING id;

-- name: ListAssignments :many
SELECT id, ticket_id, status, expires_at FROM assignment WHERE ticket_id = ?;

-- name: SetAssignmentStatus :exec
UPDATE assignment SET status = ? WHERE id = ?;

-- name: ListExpiredAssignments :many
SELECT id, ticket_id, status, expires_at FROM assignment WHERE expires_at < ?;

-- name: InsertAudit :exec
INSERT INTO ticket_audit (ticket_id, event) VALUES (?, ?);

-- name: UpdateCatalog :exec
UPDATE unrelated_catalog SET etapa = ? WHERE id = ?;
