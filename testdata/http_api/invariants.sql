-- name: email_change_clears_verified
-- Changing a profile's email must clear email_verified.
SELECT p.id FROM profile p
JOIN pre.profile o ON o.id = p.id
WHERE p.email <> o.email AND p.email_verified = 1;

-- name: revoked_is_final
-- A revoked profile can never become active again.
SELECT p.id FROM profile p
JOIN pre.profile o ON o.id = p.id
WHERE o.revoked = 1 AND p.revoked = 0;
