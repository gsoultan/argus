-- Automatic release upgrades, per update rule.
--
-- A rule could already install security or all updates in a maintenance
-- window. Now it can also move its servers to their next operating system
-- release (Ubuntu 24.04 to 26.04, Debian 12 to 13, RHEL 9 to 10) on its own:
-- in a window of its own, only once the release has been offered on that
-- server for release_delay_days, one server at a time across the
-- organization, and never again after an automatic one fails until an admin
-- says to go on (gateway_policy.release_auto_resumed_at).
--
-- agents.release_offered/_at is when the server first offered the release it
-- offers now, which is what the delay counts from.
--
-- Only added columns with defaults that keep today's behaviour (release
-- upgrades by hand only), and the one-run-per-window index widened so a
-- window's ordinary update run does not take the release upgrade's turn.
-- Nothing here can fail on rows that exist.

ALTER TABLE package_update_rules ADD COLUMN IF NOT EXISTS release_mode TEXT NOT NULL DEFAULT 'manual';
ALTER TABLE package_update_rules DROP CONSTRAINT IF EXISTS package_update_rules_release_mode_check;
ALTER TABLE package_update_rules ADD CONSTRAINT package_update_rules_release_mode_check
    CHECK (release_mode IN ('manual', 'auto'));
ALTER TABLE package_update_rules ADD COLUMN IF NOT EXISTS release_window_days INTEGER[] NOT NULL DEFAULT '{0}';
ALTER TABLE package_update_rules ADD COLUMN IF NOT EXISTS release_window_start_minute INTEGER NOT NULL DEFAULT 120;
ALTER TABLE package_update_rules ADD COLUMN IF NOT EXISTS release_window_minutes INTEGER NOT NULL DEFAULT 240;
ALTER TABLE package_update_rules ADD COLUMN IF NOT EXISTS release_delay_days INTEGER NOT NULL DEFAULT 30;
ALTER TABLE package_update_rules DROP CONSTRAINT IF EXISTS package_update_rules_release_window_start_minute_check;
ALTER TABLE package_update_rules ADD CONSTRAINT package_update_rules_release_window_start_minute_check
    CHECK (release_window_start_minute >= 0 AND release_window_start_minute <= 1439);
ALTER TABLE package_update_rules DROP CONSTRAINT IF EXISTS package_update_rules_release_window_minutes_check;
ALTER TABLE package_update_rules ADD CONSTRAINT package_update_rules_release_window_minutes_check
    CHECK (release_window_minutes >= 120 AND release_window_minutes <= 1440);
ALTER TABLE package_update_rules DROP CONSTRAINT IF EXISTS package_update_rules_release_delay_days_check;
ALTER TABLE package_update_rules ADD CONSTRAINT package_update_rules_release_delay_days_check
    CHECK (release_delay_days >= 0 AND release_delay_days <= 365);

ALTER TABLE agents ADD COLUMN IF NOT EXISTS release_offered TEXT;
ALTER TABLE agents ADD COLUMN IF NOT EXISTS release_offered_at TIMESTAMPTZ;

ALTER TABLE gateway_policy ADD COLUMN IF NOT EXISTS release_auto_resumed_at TIMESTAMPTZ;

-- One automatic run of each kind per window: the ordinary update run and the
-- release upgrade may share a window start without one refusing the other.
CREATE UNIQUE INDEX IF NOT EXISTS package_runs_one_per_window_kind
    ON package_runs (lower(hostname), window_start, (mode = 'release_upgrade')) WHERE trigger = 'automatic';
DROP INDEX IF EXISTS package_runs_one_per_window;

-- package_time_zone is the one time zone every update and release window of
-- the organization runs on, such as UTC or Asia/Jakarta. Empty, the default,
-- keeps each server's own clock.
ALTER TABLE gateway_policy ADD COLUMN IF NOT EXISTS package_time_zone TEXT NOT NULL DEFAULT '';
