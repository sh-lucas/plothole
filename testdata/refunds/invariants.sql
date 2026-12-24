-- name: refund_is_positive
-- Only the validate tag guarantees it: no request can carry a refund of zero or less.
SELECT id FROM refund WHERE cents <= 0;

-- name: refund_reason_known
SELECT id FROM refund WHERE reason NOT IN ('damaged', 'late', 'other');

-- name: refund_within_price
-- A single refund never exceeds what was paid.
SELECT r.id FROM refund r JOIN purchase p ON p.id = r.purchase_id WHERE r.cents > p.cents;

-- name: one_history_row_per_purchase
-- The trigger writes exactly one row; copying a state must not fire it again.
SELECT p.id FROM purchase p LEFT JOIN history h ON h.purchase_id = p.id GROUP BY p.id HAVING COUNT(h.id) <> 1;
