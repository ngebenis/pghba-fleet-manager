-- ============================================================
-- Create the app_settings table
--
-- Backs the Settings page's Notification Channels panel and Backup
-- Retention field, which previously only wrote to the browser's
-- localStorage ("would be API in production") — clicking Save looked
-- successful but never reached the backend, so settings reset on every
-- browser/device and were never enforced server-side.
-- ============================================================

CREATE TABLE IF NOT EXISTS app_settings (
    key         VARCHAR(64)  PRIMARY KEY,
    value       JSONB        NOT NULL DEFAULT '{}'::jsonb,
    updated_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);
