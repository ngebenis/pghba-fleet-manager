-- ============================================================
-- Create the hba_diffs table
--
-- HBAWriter.WriteAndReload saves a before/after diff of every pg_hba.conf
-- write to this table in a background goroutine, and AuditView/audit.go
-- read it back to show diffs on the audit log. The table was never created
-- by any migration, so every single write-back's diff-save has been
-- silently failing with "relation \"hba_diffs\" does not exist" since the
-- feature was built — the audit log's diff view has always been empty,
-- with nothing surfacing the failure (it's a fire-and-forget goroutine).
-- ============================================================

CREATE TABLE IF NOT EXISTS hba_diffs (
    id              BIGSERIAL   PRIMARY KEY,
    audit_log_id    BIGINT      REFERENCES audit_logs(id) ON DELETE CASCADE,
    instance_id     UUID        REFERENCES pg_instances(id) ON DELETE SET NULL,
    before_content  TEXT,
    after_content   TEXT,
    diff_lines      TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_hba_diffs_audit_log_id ON hba_diffs(audit_log_id);
CREATE INDEX IF NOT EXISTS idx_hba_diffs_instance_id  ON hba_diffs(instance_id);
CREATE INDEX IF NOT EXISTS idx_hba_diffs_created_at   ON hba_diffs(created_at);
