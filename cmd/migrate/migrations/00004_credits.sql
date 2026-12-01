-- +goose Up
CREATE TABLE credit_accounts (
    user_id TEXT PRIMARY KEY,
    balance_units INTEGER NOT NULL DEFAULT 0 CHECK (balance_units >= 0),
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE credit_ledger (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id TEXT,                          -- nullable + SET NULL: keep financial audit trail after account deletion
    delta_units INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN
        ('purchase','reserve','release','grant','task_reward','refund_manual','adjust')),
    ref TEXT,                              -- "{jobID}:{cycle}" for reserve/release
    provider_ref TEXT,                     -- stripe checkout session id for purchases
    idempotency_key TEXT NOT NULL UNIQUE,
    note TEXT,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE SET NULL
);
CREATE INDEX idx_credit_ledger_user ON credit_ledger(user_id, created_at);
CREATE INDEX idx_credit_ledger_ref ON credit_ledger(ref);

CREATE TABLE credit_rates (
    media_type TEXT PRIMARY KEY,           -- 'audio' | 'video'
    units_per_second INTEGER NOT NULL
);
INSERT INTO credit_rates (media_type, units_per_second) VALUES ('audio', 1), ('video', 3);

CREATE TABLE credit_packs (
    id TEXT PRIMARY KEY,                   -- 'small' | 'standard'
    name TEXT NOT NULL,
    credits INTEGER NOT NULL,
    units INTEGER NOT NULL,                -- credits * 180
    stripe_price_id TEXT,                  -- filled per environment (see test seed file)
    is_active BOOLEAN NOT NULL DEFAULT TRUE,
    sort_order INTEGER NOT NULL DEFAULT 0
);
INSERT INTO credit_packs (id, name, credits, units, sort_order) VALUES
    ('small',    'Small',    40,   7200, 1),
    ('standard', 'Standard', 120, 21600, 2);

ALTER TABLE processing_jobs ADD COLUMN billing_source TEXT NOT NULL DEFAULT 'legacy';
ALTER TABLE processing_jobs ADD COLUMN media_type TEXT NOT NULL DEFAULT 'audio';
ALTER TABLE processing_jobs ADD COLUMN credit_cycle INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE processing_jobs DROP COLUMN credit_cycle;
ALTER TABLE processing_jobs DROP COLUMN media_type;
ALTER TABLE processing_jobs DROP COLUMN billing_source;
DROP TABLE credit_packs;
DROP TABLE credit_rates;
DROP TABLE credit_ledger;
DROP TABLE credit_accounts;
