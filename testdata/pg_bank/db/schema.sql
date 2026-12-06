CREATE TYPE account_status AS ENUM ('open', 'frozen', 'closed');

CREATE TABLE account (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    status account_status NOT NULL DEFAULT 'open',
    balance BIGINT NOT NULL DEFAULT 0,
    overdraft_allowed BOOLEAN NOT NULL DEFAULT FALSE
);

CREATE TABLE entry (
    id BIGSERIAL PRIMARY KEY,
    account_id UUID NOT NULL REFERENCES account(id),
    amount BIGINT NOT NULL
);
