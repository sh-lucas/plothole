-- name: flag_never_set
-- Flag breaks it from any state: no rule can take credit for that.
SELECT id FROM job WHERE flag = 1;

-- name: member_role
SELECT org_id FROM member WHERE role = 'b';
