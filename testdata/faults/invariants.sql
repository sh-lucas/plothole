-- name: balance_matches_entries
-- The balance is the sum of the entries.
SELECT a.id FROM account a WHERE a.balance <> COALESCE((SELECT SUM(e.amount) FROM entry e WHERE e.account_id = a.id), 0);

-- name: ticket_has_line
-- No invariant reads receipt: a lost one still counts as a lost write.
SELECT t.code FROM ticket t WHERE NOT EXISTS (SELECT 1 FROM line l WHERE l.code = t.code);
