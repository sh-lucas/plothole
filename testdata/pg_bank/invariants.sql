-- name: balance_matches_ledger
-- The balance is the sum of the account's entries.
SELECT a.id FROM account a
WHERE a.balance <> COALESCE((SELECT SUM(e.amount) FROM entry e WHERE e.account_id = a.id), 0);

-- name: balance_not_negative
-- Balances never go negative.
SELECT a.id FROM account a WHERE a.balance < 0;

-- name: closed_is_final
-- A closed account never changes status again (transition: pre.* is the state before the request).
SELECT a.id FROM account a JOIN pre.account o ON o.id = a.id
WHERE o.status = 'closed' AND a.status <> 'closed';
