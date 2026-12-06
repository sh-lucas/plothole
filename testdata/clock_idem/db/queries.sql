-- name: InsertCoupon :one
INSERT INTO coupon (status, uses, expires_at) VALUES ('active', 0, ?) RETURNING id;

-- name: GetCoupon :one
SELECT id, status, uses, expires_at FROM coupon WHERE id = ?;

-- name: MarkRedeemed :exec
UPDATE coupon SET status = 'redeemed', uses = uses + 1 WHERE id = ?;

-- name: SetCouponStatus :exec
UPDATE coupon SET status = ? WHERE id = ?;
