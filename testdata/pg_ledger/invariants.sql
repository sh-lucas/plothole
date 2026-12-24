-- name: no_self_posting
-- A journal must not debit and credit the same account.
SELECT d.journal_id FROM posting d
JOIN posting c ON c.journal_id = d.journal_id AND c.account_id = d.account_id
WHERE d.side = 'debit' AND c.side = 'credit';

-- name: memo_not_blank
-- Every journal says what it is for.
SELECT id FROM journal WHERE btrim(memo) = '';

-- name: user_not_overdrawn
-- A user account never goes below zero.
SELECT account_id FROM account_balance WHERE kind = 'user' AND balance < 0;

-- name: one_audit_row_per_journal
-- The audit trigger writes exactly one row per journal.
SELECT j.id FROM journal j LEFT JOIN audit a ON a.journal_id = j.id GROUP BY j.id HAVING COUNT(a.id) <> 1;

-- name: postings_append_only
-- A posting never changes or disappears.
SELECT o.id FROM pre.posting o LEFT JOIN posting n ON n.id = o.id
WHERE n.id IS NULL OR n.amount <> o.amount OR n.side <> o.side;

-- name: owner_present
-- Every account has an owner.
SELECT id FROM account WHERE owner = '';
