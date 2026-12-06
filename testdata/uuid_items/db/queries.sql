-- name: InsertItem :exec
INSERT INTO item (id, status, stock) VALUES (?, 'draft', 0);

-- name: GetItem :one
SELECT id, status, stock FROM item WHERE id = ?;

-- name: AddItemStock :exec
UPDATE item SET stock = stock + ? WHERE id = ?;

-- name: SetItemStatus :exec
UPDATE item SET status = ? WHERE id = ?;

-- name: AttachItemTag :exec
INSERT INTO item_tag (item_id, tag_id, active) VALUES (?, ?, 1);

-- name: DeactivateItemTags :exec
UPDATE item_tag SET active = 0 WHERE item_id = ?;
