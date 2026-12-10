-- name: one_accepted_offer_per_listing
-- A listing has at most one accepted offer.
SELECT o.listing_id FROM offer o
WHERE o.status = 'accepted'
GROUP BY o.listing_id
HAVING COUNT(*) > 1;

-- name: released_escrow_requires_sold
-- Money is only released to the seller for a listing that is sold.
SELECT e.id FROM escrow e
JOIN offer o ON o.id = e.offer_id
JOIN listing l ON l.id = o.listing_id
WHERE e.status = 'released' AND l.status <> 'sold';

-- name: no_double_payout
-- A listing pays out to the seller at most once.
SELECT o.listing_id FROM escrow e
JOIN offer o ON o.id = e.offer_id
WHERE e.status = 'released'
GROUP BY o.listing_id
HAVING COUNT(*) > 1;

-- name: sold_requires_released_escrow
-- A sold listing has a released escrow.
SELECT l.id FROM listing l
WHERE l.status = 'sold'
  AND NOT EXISTS (
    SELECT 1 FROM escrow e JOIN offer o ON o.id = e.offer_id
    WHERE o.listing_id = l.id AND e.status = 'released'
  );

-- name: sold_is_final
-- A sold listing never changes status again.
SELECT l.id FROM listing l JOIN pre.listing p ON p.id = l.id
WHERE p.status = 'sold' AND l.status <> 'sold';
