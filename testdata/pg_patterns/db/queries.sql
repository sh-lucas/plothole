-- name: GetUser :one
SELECT id, cpf, email, email_verified_at, phone, contact_version, active
FROM users WHERE id = $1;

-- name: GetUserForUpdate :one
SELECT id, cpf, email, email_verified_at, phone, contact_version, active
FROM users WHERE id = $1 FOR UPDATE;

-- name: ApplyContactSafe :exec
UPDATE users
SET email = $1,
    email_verified_at = CASE WHEN email = $1 THEN email_verified_at ELSE NULL END,
    contact_version = contact_version + 1
WHERE id = $2;

-- name: ApplyContactKeepVerified :exec
UPDATE users
SET email = $1,
    contact_version = contact_version + 1
WHERE id = $2;

-- name: ApplyContactSetVersion :exec
UPDATE users
SET email = $1,
    email_verified_at = CASE WHEN email = $1 THEN email_verified_at ELSE NULL END,
    contact_version = $2
WHERE id = $3;

-- name: VerifyEmail :exec
UPDATE users
SET email_verified_at = $1
WHERE id = $2 AND active AND contact_version = $3;

-- name: InsertContactAudit :exec
INSERT INTO contact_audit (user_id, old_email, new_email) VALUES ($1, $2, $3);

-- name: DeleteContactAuditForUser :exec
DELETE FROM contact_audit WHERE user_id = $1;

-- name: InsertProfile :exec
INSERT INTO service_profiles (user_id, client_id, local_subject, expires_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (user_id, client_id) DO NOTHING;

-- name: GetProfile :one
SELECT user_id, client_id, local_subject, expires_at, revoked_at
FROM service_profiles WHERE user_id = $1 AND client_id = $2;

-- name: RevokeProfile :exec
UPDATE service_profiles
SET revoked_at = $1
WHERE user_id = $2 AND client_id = $3 AND revoked_at IS NULL;
