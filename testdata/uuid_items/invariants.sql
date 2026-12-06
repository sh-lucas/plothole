-- name: archived_without_active_tag
-- An archived item must not have active tags.
SELECT i.id FROM item i
WHERE i.status = 'archived'
  AND EXISTS (
    SELECT 1 FROM item_tag t
    WHERE t.item_id = i.id AND t.active = 1
  );

-- name: stock_non_negative
-- Item stock never goes negative.
SELECT i.id FROM item i WHERE i.stock < 0;
