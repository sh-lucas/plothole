-- name: CreateProfile :one
INSERT INTO profile (local_subject, email) VALUES (?, ?) RETURNING id;

-- name: GetProfileBySubject :one
SELECT id, local_subject, email, email_verified, contact_version, revoked
FROM profile WHERE local_subject = ?;

-- name: UpdateProfileEmailKeepVerified :exec
UPDATE profile
SET email = ?, contact_version = contact_version + 1
WHERE local_subject = ? AND revoked = 0;

-- name: VerifyProfileEmail :exec
UPDATE profile
SET email_verified = 1
WHERE local_subject = ? AND revoked = 0;

-- name: RevokeProfile :exec
UPDATE profile
SET revoked = 1
WHERE local_subject = ? AND revoked = 0;

-- name: BumpVersion :exec
UPDATE profile
SET contact_version = contact_version + 1
WHERE local_subject = ? AND revoked = 0;
