-- The role a statement Argus ran as its object's owner (pg.as_owner) ran
-- as: the owner the agent read when it ran, kept on the run's record beside
-- who asked and who approved. See tunnel/maint_owner.go.
--
-- An added column with a default only: nothing to rewrite on a populated
-- database, and a version from before ignores it.
ALTER TABLE db_maint_runs ADD COLUMN IF NOT EXISTS ran_as TEXT NOT NULL DEFAULT '';
