-- name: email_change_resets_verification
-- Changing a user's email must clear email_verified_at and advance contact_version.
SELECT u.id FROM users u
JOIN pre.users o ON o.id = u.id
WHERE u.email <> o.email
  AND (u.email_verified_at IS NOT NULL OR u.contact_version <= o.contact_version);

-- name: audit_log_append_only
-- Contact audit rows are append-only and must never be deleted.
SELECT o.id FROM pre.contact_audit o
LEFT JOIN contact_audit c ON c.id = o.id
WHERE c.id IS NULL;

-- name: contact_version_matches_audit
-- Each contact_version increment corresponds to exactly one contact_audit entry.
SELECT u.id FROM users u
WHERE u.contact_version <> (SELECT COUNT(*) FROM contact_audit a WHERE a.user_id = u.id);

-- name: revoked_is_final
-- Once a service profile is revoked, it must stay revoked.
SELECT p.user_id FROM service_profiles p
JOIN pre.service_profiles o ON o.user_id = p.user_id AND o.client_id = p.client_id
WHERE o.revoked_at IS NOT NULL AND p.revoked_at IS NULL;

-- name: contact_version_non_negative
-- contact_version must never become negative.
SELECT u.id FROM users u
WHERE u.contact_version < 0;
