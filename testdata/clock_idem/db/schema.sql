CREATE TABLE coupon (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  status     TEXT NOT NULL CHECK (status IN ('active','redeemed','expired')),
  uses       INTEGER NOT NULL DEFAULT 0,
  expires_at TEXT NOT NULL
);
