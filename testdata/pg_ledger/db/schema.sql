CREATE TYPE side AS ENUM ('debit', 'credit');

CREATE TABLE account (
    id       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner    text NOT NULL CHECK (owner <> ''),
    kind     text NOT NULL CHECK (kind IN ('user', 'system')),
    currency text NOT NULL CHECK (currency ~ '^[A-Z]{3}$')
);

CREATE TABLE journal (
    id   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    memo text NOT NULL
);

CREATE TABLE posting (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    journal_id uuid NOT NULL REFERENCES journal (id),
    account_id uuid NOT NULL REFERENCES account (id),
    side       side NOT NULL,
    amount     bigint NOT NULL CHECK (amount > 0)
);

CREATE TABLE audit (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    journal_id uuid NOT NULL REFERENCES journal (id)
);

-- Balances are derived, never stored.
CREATE VIEW account_balance AS
SELECT a.id AS account_id, a.kind,
       COALESCE(SUM(CASE p.side WHEN 'credit' THEN p.amount ELSE -p.amount END), 0) AS balance
FROM account a LEFT JOIN posting p ON p.account_id = a.id
GROUP BY a.id, a.kind;

-- Checked at COMMIT, once every posting exists.
CREATE FUNCTION journal_is_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM posting WHERE journal_id = NEW.id) THEN
        RAISE EXCEPTION 'journal % has no postings', NEW.id USING ERRCODE = 'check_violation';
    END IF;
    IF (SELECT SUM(CASE side WHEN 'debit' THEN amount ELSE -amount END) FROM posting WHERE journal_id = NEW.id) <> 0 THEN
        RAISE EXCEPTION 'journal % is not balanced', NEW.id USING ERRCODE = 'check_violation';
    END IF;
    RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER journal_balanced AFTER INSERT ON journal
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION journal_is_balanced();

CREATE FUNCTION journal_audit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO audit (journal_id) VALUES (NEW.id);
    RETURN NULL;
END $$;
CREATE TRIGGER journal_audited AFTER INSERT ON journal FOR EACH ROW EXECUTE FUNCTION journal_audit();

CREATE FUNCTION forbid_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME USING ERRCODE = 'restrict_violation';
END $$;
CREATE TRIGGER journal_append_only BEFORE UPDATE OR DELETE ON journal FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER posting_append_only BEFORE UPDATE OR DELETE ON posting FOR EACH ROW EXECUTE FUNCTION forbid_change();
