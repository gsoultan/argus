-- Which machine an agent's credential is in use on.
--
-- A server cloned from an enrolled one carries its credential, and reported
-- as the original: two machines under one name, their sessions mixed. The
-- agent sends a fingerprint of the machine it runs on; the credential holds
-- to the machine using it, and a second one is refused while the first is
-- still reporting.
ALTER TABLE agent_credentials ADD COLUMN IF NOT EXISTS machine TEXT;
ALTER TABLE agent_credentials ADD COLUMN IF NOT EXISTS machine_seen_at TIMESTAMPTZ;
ALTER TABLE agent_credentials ADD COLUMN IF NOT EXISTS machine_refused_at TIMESTAMPTZ;
