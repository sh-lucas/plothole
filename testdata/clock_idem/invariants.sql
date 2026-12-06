-- name: redeemed_is_final
-- A redeemed coupon must never change status (e.g. to expired once its deadline passes).
SELECT c.id FROM coupon c
JOIN pre.coupon o ON o.id = c.id
WHERE o.status = 'redeemed' AND c.status <> 'redeemed';

-- name: uses_non_negative
-- Coupon usage count is never negative.
SELECT id FROM coupon WHERE uses < 0;
