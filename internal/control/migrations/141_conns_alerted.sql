-- The "connections nearly full" alert (cdc_watch.go, tunnel/pgconns.go).
--
-- The change capture watch already reads every Postgres server every few
-- minutes as the server's postgres account; it now also reads how many of
-- max_connections are taken, and rings once when nine in ten of the slots
-- an ordinary role may take are. conns_alerted says that alert is open, so
-- it rings once rather than every reading, and closes when fewer than eight
-- in ten are.
--
-- One added column with a default: nothing to rewrite on a populated
-- database, and a version from before ignores it.

ALTER TABLE cdc_servers ADD COLUMN IF NOT EXISTS conns_alerted BOOLEAN NOT NULL DEFAULT false;
