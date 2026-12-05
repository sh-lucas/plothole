-- name: InsertOrder :one
INSERT INTO orders (status) VALUES ('pending') RETURNING id;

-- name: GetOrder :one
SELECT id, status FROM orders WHERE id = ?;

-- name: SetOrderStatus :exec
UPDATE orders SET status = ? WHERE id = ?;

-- name: InsertPayment :exec
INSERT INTO payment (order_id, status) VALUES (?, 'confirmed');

-- name: RefundPayments :exec
UPDATE payment SET status = 'refunded' WHERE order_id = ? AND status = 'confirmed';
