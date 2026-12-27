CREATE TABLE purchase (
    id     INTEGER PRIMARY KEY,
    status TEXT NOT NULL CHECK (status IN ('open', 'paid', 'refunded')),
    cents  INTEGER NOT NULL DEFAULT 0 CHECK (cents >= 0)
) STRICT;

CREATE TABLE refund (
    id          INTEGER PRIMARY KEY,
    purchase_id INTEGER NOT NULL REFERENCES purchase (id),
    cents       INTEGER NOT NULL,
    reason      TEXT NOT NULL
) STRICT;

CREATE TABLE history (
    id          INTEGER PRIMARY KEY,
    purchase_id INTEGER NOT NULL REFERENCES purchase (id),
    status      TEXT NOT NULL
) STRICT;

CREATE TRIGGER purchase_created AFTER INSERT ON purchase BEGIN
    INSERT INTO history (purchase_id, status) VALUES (NEW.id, NEW.status);
END;
