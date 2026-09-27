-- +goose Up
ALTER TABLE invoices ADD COLUMN provider_customer_id TEXT;
ALTER TABLE invoices ADD COLUMN provider_subscription_id TEXT;
ALTER TABLE invoices ADD COLUMN updated_at TIMESTAMP;

ALTER TABLE payment_transactions ADD COLUMN invoice_id TEXT;
ALTER TABLE payment_transactions ADD COLUMN provider_invoice_id TEXT;
ALTER TABLE payment_transactions ADD COLUMN refund_reason TEXT;

-- +goose Down
ALTER TABLE invoices DROP COLUMN provider_customer_id;
ALTER TABLE invoices DROP COLUMN provider_subscription_id;
ALTER TABLE invoices DROP COLUMN updated_at;

ALTER TABLE payment_transactions DROP COLUMN invoice_id;
ALTER TABLE payment_transactions DROP COLUMN provider_invoice_id;
ALTER TABLE payment_transactions DROP COLUMN refund_reason;