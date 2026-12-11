-- ============================================================
-- Add "hostgssenc" to the rule_type enum
--
-- hba_parser.go has always accepted "hostgssenc" as a valid pg_hba.conf
-- record type (it is a real one — host rows that require GSSAPI
-- encryption, distinct from "hostnogssenc" which forbids it) — but the
-- rule_type enum created in 001_init.sql only ever defined
-- ('local', 'host', 'hostssl', 'hostnossl', 'hostnogssenc'), missing
-- "hostgssenc". Any real pg_hba.conf line using it parsed fine but
-- failed to insert with "invalid input value for enum rule_type", one
-- of the "N failed" counts importHBAForInstance now surfaces instead of
-- swallowing (see fix/local-rule-import-and-missing-icons).
-- ============================================================

ALTER TYPE rule_type ADD VALUE IF NOT EXISTS 'hostgssenc';
