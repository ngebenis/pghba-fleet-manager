-- ============================================================
-- Add "Staging" to the env_type enum
--
-- The environment dropdown/filter in every view (HostsView, RulesView,
-- InstancesView, TempAccessView, DashboardView) has always offered
-- "Staging" as a selectable option, but the env_type enum created in
-- 001_init.sql only ever defined ('Development', 'UAT', 'Production').
-- Saving a host (or anything else carrying an environment) as Staging
-- fails with "invalid input value for enum env_type" — the same class
-- of bug already fixed for rule_type/hostgssenc in 009.
-- ============================================================

ALTER TYPE env_type ADD VALUE IF NOT EXISTS 'Staging';
