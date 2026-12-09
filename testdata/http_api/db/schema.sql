CREATE TABLE profile (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  local_subject   TEXT NOT NULL UNIQUE,
  email           TEXT NOT NULL CHECK (email LIKE '%@%.%'),
  email_verified  INTEGER NOT NULL DEFAULT 0 CHECK (email_verified IN (0, 1)),
  contact_version INTEGER NOT NULL DEFAULT 0,
  revoked         INTEGER NOT NULL DEFAULT 0 CHECK (revoked IN (0, 1))
) STRICT;
