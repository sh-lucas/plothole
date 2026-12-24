-- name: InsertPurchase :exec
INSERT INTO purchase (status, cents) VALUES ('open', ?);

-- name: GetPurchase :one
SELECT id, status, cents FROM purchase WHERE id = ?;

-- name: MarkPaid :execrows
UPDATE purchase SET status = 'paid' WHERE id = ? AND status = 'open';

-- name: InsertRefund :exec
INSERT INTO refund (purchase_id, cents, reason) VALUES (?, ?, ?);
