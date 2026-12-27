CREATE TABLE job (id INTEGER PRIMARY KEY, status TEXT NOT NULL CHECK (status IN ('open','done','paid')), flag INTEGER NOT NULL DEFAULT 0 CHECK (flag IN (0,1)));
CREATE TABLE member (org_id INTEGER NOT NULL, user_id INTEGER NOT NULL, role TEXT NOT NULL CHECK (role IN ('a','b')), PRIMARY KEY (org_id, user_id));
-- its primary key has the name of half of member's
CREATE TABLE profile (user_id INTEGER PRIMARY KEY, name TEXT NOT NULL);
