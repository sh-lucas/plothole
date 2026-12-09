CREATE TABLE ticket (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  status     TEXT NOT NULL CHECK (status IN ('draft','queued','assigned','done','paid','cancelled')),
  checked    INTEGER NOT NULL DEFAULT 0 CHECK (checked IN (0,1)),
  editado_em TEXT NOT NULL DEFAULT '2026-01-01 00:00:00'
) STRICT;

CREATE TABLE assignment (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  ticket_id  INTEGER NOT NULL REFERENCES ticket(id) ON DELETE CASCADE,
  status     TEXT NOT NULL CHECK (status IN ('active','completed','expired')),
  expires_at TEXT NOT NULL
) STRICT;

CREATE TABLE ticket_audit (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  ticket_id  INTEGER NOT NULL,
  event      TEXT NOT NULL
) STRICT;

CREATE TRIGGER trg_ticket_deleted AFTER DELETE ON ticket
BEGIN
  INSERT INTO ticket_audit (ticket_id, event) VALUES (OLD.id, 'deleted');
END;

CREATE TABLE unrelated_catalog (
  id    INTEGER PRIMARY KEY AUTOINCREMENT,
  etapa TEXT NOT NULL CHECK (etapa IN ('sem_cidades','ativo'))
) STRICT;
