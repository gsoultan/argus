-- What a node Argus made of a Postgres is for (db_replica_purpose.go):
--
--   standby   a copy that keeps up and takes reads; it never becomes the
--             primary. It may apply the primary's changes late
--             (apply_delay_s, recovery_min_apply_delay), so a table dropped
--             or rows updated by mistake can still be read on it; and it may
--             be paused while someone does.
--   failover  a member of the database's cluster, which Argus may promote.
--             It is never delayed.
--
-- Every existing replica that is in a cluster, or rejoined one, is failover;
-- every other is standby, as it was made. Nothing else changes.

ALTER TABLE database_replicas ADD COLUMN IF NOT EXISTS purpose TEXT NOT NULL DEFAULT 'standby';
ALTER TABLE database_replicas ADD COLUMN IF NOT EXISTS apply_delay_s INT NOT NULL DEFAULT 0;
-- Set while a person has paused replay on the standby from Argus.
ALTER TABLE database_replicas ADD COLUMN IF NOT EXISTS paused_at TIMESTAMPTZ;
ALTER TABLE database_replicas ADD COLUMN IF NOT EXISTS paused_by TEXT NOT NULL DEFAULT '';
DO $$ BEGIN
    ALTER TABLE database_replicas ADD CONSTRAINT database_replicas_purpose_check
        CHECK (purpose IN ('standby', 'failover')
               AND apply_delay_s BETWEEN 0 AND 604800
               AND (purpose = 'standby' OR apply_delay_s = 0));
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;

UPDATE database_replicas r SET purpose = 'failover'
 WHERE purpose = 'standby'
   AND (r.rejoin OR EXISTS (SELECT 1 FROM database_cluster_members m WHERE m.database_id = r.replica_database_id));
