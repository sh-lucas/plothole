-- name: balance_matches_entries
-- The balance is the sum of the entries.
SELECT a.id FROM account a WHERE a.balance <> COALESCE((SELECT SUM(e.amount) FROM entry e WHERE e.account_id = a.id), 0);

-- name: receipt_has_entry
-- Reads receipt so that it is part of the state.
SELECT r.id FROM receipt r WHERE NOT EXISTS (SELECT 1 FROM entry e WHERE e.account_id = r.account_id);
