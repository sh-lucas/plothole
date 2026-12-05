CREATE TABLE account (
  id      INTEGER PRIMARY KEY AUTOINCREMENT,
  status  TEXT NOT NULL CHECK (status IN ('open','frozen','closed')),
  balance INTEGER NOT NULL
);
CREATE TABLE entry (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  account_id INTEGER NOT NULL REFERENCES account(id),
  amount     INTEGER NOT NULL
);
CREATE TABLE hold (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  account_id INTEGER NOT NULL REFERENCES account(id),
  status     TEXT NOT NULL CHECK (status IN ('active','released'))
);
