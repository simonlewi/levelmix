-- +goose Up
-- Preview system (HANDOFF-preview-system.md section 3). Existing jobs are
-- is_preview = FALSE and count as paid; no backfill.
ALTER TABLE processing_jobs ADD COLUMN is_preview BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE processing_jobs ADD COLUMN unlocked_at TIMESTAMP;            -- NULL = not paid yet (preview jobs only)
ALTER TABLE processing_jobs ADD COLUMN preview_expires_at TIMESTAMP;     -- set when the preview is ready
ALTER TABLE processing_jobs ADD COLUMN decoded_duration_seconds INTEGER; -- measured by the worker, billing source of truth
ALTER TABLE processing_jobs ADD COLUMN preset TEXT;                      -- for "Try another preset" prefill
ALTER TABLE processing_jobs ADD COLUMN processing_mode TEXT;
ALTER TABLE processing_jobs ADD COLUMN noise_reduction BOOLEAN NOT NULL DEFAULT FALSE;
CREATE INDEX idx_processing_jobs_user_preview ON processing_jobs(user_id, is_preview, created_at);

-- +goose Down
DROP INDEX idx_processing_jobs_user_preview;
ALTER TABLE processing_jobs DROP COLUMN noise_reduction;
ALTER TABLE processing_jobs DROP COLUMN processing_mode;
ALTER TABLE processing_jobs DROP COLUMN preset;
ALTER TABLE processing_jobs DROP COLUMN decoded_duration_seconds;
ALTER TABLE processing_jobs DROP COLUMN preview_expires_at;
ALTER TABLE processing_jobs DROP COLUMN unlocked_at;
ALTER TABLE processing_jobs DROP COLUMN is_preview;
