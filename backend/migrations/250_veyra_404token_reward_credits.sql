CREATE TABLE IF NOT EXISTS veyra_404token_reward_receipts (
    receipt_id TEXT PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    credited_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS veyra_404token_reward_batches (
    id BIGSERIAL PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    images INTEGER NOT NULL CHECK (images BETWEEN 1 AND 100),
    balance_after NUMERIC(20,8) NOT NULL,
    credited_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS veyra_404token_reward_batches_user_idx
    ON veyra_404token_reward_batches (user_id, id DESC);
