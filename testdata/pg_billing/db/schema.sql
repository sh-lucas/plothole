CREATE TABLE customer (
  id   BIGSERIAL PRIMARY KEY,
  name TEXT NOT NULL DEFAULT 'customer'
);

CREATE TABLE subscription (
  id          BIGSERIAL PRIMARY KEY,
  customer_id BIGINT NOT NULL REFERENCES customer (id),
  kind        TEXT NOT NULL CHECK (kind IN ('trial', 'paid')),
  status      TEXT NOT NULL CHECK (status IN ('trialing', 'active', 'past_due', 'canceled')),
  period_end  TIMESTAMPTZ NOT NULL
);

CREATE TABLE invoice (
  id              BIGSERIAL PRIMARY KEY,
  subscription_id BIGINT NOT NULL REFERENCES subscription (id),
  status          TEXT NOT NULL CHECK (status IN ('open', 'paid', 'void')),
  period_end      TIMESTAMPTZ NOT NULL
);
