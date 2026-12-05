-- name: shipped_requires_confirmed_payment
-- An order can only reach 'shipped' with a confirmed payment.
SELECT o.id FROM orders o
WHERE o.status = 'shipped'
  AND NOT EXISTS (
    SELECT 1 FROM payment p
    WHERE p.order_id = o.id AND p.status = 'confirmed'
  );
