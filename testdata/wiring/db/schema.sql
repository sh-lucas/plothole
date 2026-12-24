CREATE TABLE item (id INTEGER PRIMARY KEY, status TEXT NOT NULL CHECK (status IN ('open','done')), qty INTEGER NOT NULL DEFAULT 0);
CREATE TABLE log (id INTEGER PRIMARY KEY, item_id INTEGER NOT NULL, n INTEGER NOT NULL);
-- SQLite fires the newest trigger first: the clamp runs before the copy
CREATE TRIGGER zz_copy AFTER INSERT ON item BEGIN
  INSERT INTO log (item_id, n) SELECT id, qty FROM item WHERE id = NEW.id;
END;
CREATE TRIGGER aa_clamp AFTER INSERT ON item BEGIN
  UPDATE item SET qty = 0 WHERE id = NEW.id AND qty < 0;
END;
