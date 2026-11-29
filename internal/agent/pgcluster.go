package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gsoultan/caduceus"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The cluster steps that run as the postgres account, through the helper (see
tunnel/pgcluster.go for the whole). The root half, which stops and starts
the service and keeps the lease, is pgcluster_job.go.

	cluster-probe    reads what this server is, edits nothing
	cluster-promote  pg_promote(), waiting for it
	cluster-follow   points this running replica at a new primary
	cluster-slot     makes a follower's physical slot on this new primary
	cluster-standby  writes standby.signal and the connection into a stopped
	                 server's data directory, so it starts as a replica
*/

// clusterProbeRow is what cluster-probe reads, with the checkpointer's pid
// for the root half to find the service by.
type clusterProbeRow struct {
	tunnel.PGClusterProbe
	Checkpointer int `json:"checkpointer"`
}

// ClusterStandby is what the standby helper step writes. Conninfo has no
// password: the helper's request is on its command line, so the password
// this server made for its replication role comes on stdin and is added
// there.
type ClusterStandby struct {
	DataDir  string `json:"dataDir"`
	Conninfo string `json:"conninfo"`
	Slot     string `json:"slot"`
}

func pgClusterOp(ctx context.Context, conn *caduceus.Conn, req PGAdminRequest) PGAdminResult {
	version := conn.Wire().ParameterStatus("server_version")
	var (
		data any
		err  error
	)
	switch req.Op {
	case "cluster-probe":
		data, err = clusterProbe(ctx, conn)
	case "cluster-promote":
		data, err = clusterPromote(ctx, conn)
	case "cluster-follow":
		data, err = clusterFollow(ctx, conn, req.Cluster)
	case "cluster-slot":
		data, err = clusterMakeSlot(ctx, conn, req.Cluster)
	default:
		return PGAdminResult{Error: "unknown operation " + req.Op, Version: version}
	}
	if err != nil {
		return PGAdminResult{Error: err.Error(), Version: version}
	}
	b, _ := json.Marshal(data)
	return PGAdminResult{OK: true, Version: version, Data: b}
}

func clusterProbe(ctx context.Context, conn *caduceus.Conn) (clusterProbeRow, error) {
	v, err := row(ctx, conn, `SELECT pg_is_in_recovery(), current_setting('server_version_num'), current_setting('data_directory'),
		CASE WHEN pg_is_in_recovery() THEN '' ELSE pg_current_wal_lsn()::text END,
		coalesce(pg_last_wal_receive_lsn()::text, ''), coalesce(pg_last_wal_replay_lsn()::text, ''),
		coalesce((SELECT received_tli FROM pg_stat_wal_receiver LIMIT 1), (SELECT timeline_id FROM pg_control_checkpoint())),
		coalesce((SELECT status FROM pg_stat_wal_receiver LIMIT 1), ''),
		coalesce((SELECT sender_host FROM pg_stat_wal_receiver LIMIT 1), ''),
		coalesce((SELECT sender_port FROM pg_stat_wal_receiver LIMIT 1), 0),
		(SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming' AND application_name <> 'pg_basebackup'),
		coalesce((SELECT string_agg(slot_name, ',' ORDER BY slot_name) FROM pg_replication_slots
		  WHERE slot_type = 'physical' AND slot_name LIKE 'argus\_replica\_%'), ''),
		coalesce((SELECT pid FROM pg_stat_activity WHERE backend_type = 'checkpointer' LIMIT 1), 0)`)
	if err != nil {
		return clusterProbeRow{}, err
	}
	p := clusterProbeRow{PGClusterProbe: tunnel.PGClusterProbe{Running: true, InRecovery: string(v[0]) == "t", DataDir: string(v[2])}}
	num := func(b []byte) int { n, _ := strconv.Atoi(string(b)); return n }
	lsn := func(b []byte) uint64 { n, _ := tunnel.ParseLSN(string(b)); return n }
	p.VersionNum, p.Timeline = num(v[1]), num(v[6])
	p.ReceiveLSN, p.ReplayLSN = lsn(v[4]), lsn(v[5])
	p.LSN = max(lsn(v[3]), p.ReceiveLSN, p.ReplayLSN)
	p.Receiving = string(v[7]) == "streaming"
	p.SenderHost, p.SenderPort = string(v[8]), num(v[9])
	p.Streaming = num(v[10])
	if s := string(v[11]); s != "" {
		p.Slots = strings.Split(s, ",")
	}
	p.Checkpointer = num(v[12])
	return p, nil
}

func clusterPromote(ctx context.Context, conn *caduceus.Conn) (tunnel.PGClusterProbe, error) {
	p, err := clusterProbe(ctx, conn)
	if err != nil {
		return p.PGClusterProbe, err
	}
	if !p.InRecovery {
		p.Done = "already a primary"
		return p.PGClusterProbe, nil
	}
	v, err := row(ctx, conn, `SELECT pg_promote(true, 60)`)
	if err != nil {
		return p.PGClusterProbe, err
	}
	if v == nil || string(v[0]) != "t" {
		return p.PGClusterProbe, errors.New("Postgres did not finish promoting within 60 seconds")
	}
	if p, err = clusterProbe(ctx, conn); err != nil {
		return p.PGClusterProbe, err
	}
	p.Done = "promoted"
	return p.PGClusterProbe, nil
}

// clusterFollow points a running replica at a new primary: the connection
// it has, with the host and port changed, so the password pg_basebackup
// wrote here stays here.
func clusterFollow(ctx context.Context, conn *caduceus.Conn, g *tunnel.GrantCluster) (tunnel.PGClusterProbe, error) {
	if g == nil || g.Op != tunnel.ClusterFollow {
		return tunnel.PGClusterProbe{}, errors.New("no primary to follow")
	}
	p, err := clusterProbe(ctx, conn)
	if err != nil {
		return p.PGClusterProbe, err
	}
	if !p.InRecovery {
		return p.PGClusterProbe, errors.New("this server is a primary; only a replica can follow another")
	}
	if p.VersionNum < 130000 {
		return p.PGClusterProbe, errors.New("following a new primary without a restart needs Postgres 13 or later")
	}
	v, err := row(ctx, conn, `SELECT current_setting('primary_conninfo'), current_setting('primary_slot_name')`)
	if err != nil {
		return p.PGClusterProbe, err
	}
	port := strconv.Itoa(g.PrimaryPort)
	if p.SenderHost == g.PrimaryHost && p.SenderPort == g.PrimaryPort && string(v[1]) == g.Slot {
		p.Done = "already following " + g.PrimaryHost + ":" + port
		return p.PGClusterProbe, nil
	}
	ci, err := withConninfo(string(v[0]), map[string]string{"host": g.PrimaryHost, "port": port})
	if err != nil {
		return p.PGClusterProbe, err
	}
	if err := execAll(ctx, conn,
		"ALTER SYSTEM SET primary_conninfo = "+caduceus.QuoteLiteral(ci),
		"ALTER SYSTEM SET primary_slot_name = "+caduceus.QuoteLiteral(g.Slot),
		"SELECT pg_reload_conf()"); err != nil {
		return p.PGClusterProbe, err
	}
	p.Done = "following " + g.PrimaryHost + ":" + port
	return p.PGClusterProbe, nil
}

// clusterMakeSlot makes a follower's slot on this primary, reserving WAL
// from now so nothing the follower needs is recycled before it connects.
func clusterMakeSlot(ctx context.Context, conn *caduceus.Conn, g *tunnel.GrantCluster) (tunnel.PGClusterProbe, error) {
	if g == nil || !tunnel.ValidClusterSlot(g.Slot) {
		return tunnel.PGClusterProbe{}, errors.New("no slot named")
	}
	p, err := clusterProbe(ctx, conn)
	if err != nil {
		return p.PGClusterProbe, err
	}
	if p.InRecovery {
		return p.PGClusterProbe, errors.New("this server is a replica; a follower's slot goes on the primary")
	}
	v, err := row(ctx, conn, `SELECT slot_type FROM pg_replication_slots WHERE slot_name = $1`, g.Slot)
	if err != nil {
		return p.PGClusterProbe, err
	}
	switch {
	case v != nil && string(v[0]) != "physical":
		return p.PGClusterProbe, fmt.Errorf("a %s slot named %s exists and Argus did not make it", v[0], g.Slot)
	case v != nil:
		p.Done = "slot " + g.Slot + " was there"
	default:
		if _, err := row(ctx, conn, `SELECT pg_create_physical_replication_slot($1, true)`, g.Slot); err != nil {
			return p.PGClusterProbe, err
		}
		p.Done = "made slot " + g.Slot
	}
	return p.PGClusterProbe, nil
}

// connPairs is a libpq key=value connection string, in order.
type connPairs [][2]string

// parseConninfo reads a key=value connection string, values bare or in
// single quotes with backslash escapes.
func parseConninfo(s string) (connPairs, error) {
	var out connPairs
	i := 0
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n') {
			i++
		}
		if i >= len(s) {
			return out, nil
		}
		eq := strings.IndexByte(s[i:], '=')
		if eq <= 0 {
			return nil, errors.New("the replica's primary_conninfo is not key=value pairs")
		}
		key := strings.TrimSpace(s[i : i+eq])
		i += eq + 1
		for i < len(s) && s[i] == ' ' {
			i++
		}
		var val strings.Builder
		if i < len(s) && s[i] == '\'' {
			i++
			closed := false
			for i < len(s) {
				c := s[i]
				if c == '\\' && i+1 < len(s) {
					val.WriteByte(s[i+1])
					i += 2
					continue
				}
				if c == '\'' {
					i++
					closed = true
					break
				}
				val.WriteByte(c)
				i++
			}
			if !closed {
				return nil, errors.New("the replica's primary_conninfo has an unclosed quote")
			}
		} else {
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\n' {
				val.WriteByte(s[i])
				i++
			}
		}
		out = append(out, [2]string{key, val.String()})
	}
}

// String writes it back, every value quoted.
func (c connPairs) String() string {
	parts := make([]string, len(c))
	for i, kv := range c {
		v := strings.ReplaceAll(strings.ReplaceAll(kv[1], `\`, `\\`), `'`, `\'`)
		parts[i] = kv[0] + "='" + v + "'"
	}
	return strings.Join(parts, " ")
}

// withConninfo is s with each key in set replaced, or added at the end.
func withConninfo(s string, set map[string]string) (string, error) {
	c, err := parseConninfo(s)
	if err != nil {
		return "", err
	}
	if len(c) == 0 {
		return "", errors.New("the replica has no primary_conninfo to change")
	}
	done := map[string]bool{}
	for i, kv := range c {
		if v, ok := set[kv[0]]; ok {
			c[i][1] = v
			done[kv[0]] = true
		}
	}
	for _, k := range []string{"host", "port", "user", "password", "application_name", "sslmode"} {
		if v, ok := set[k]; ok && !done[k] {
			c = append(c, [2]string{k, v})
		}
	}
	return c.String(), nil
}

// writeStandby makes a stopped server's data directory start as a replica
// of the primary in s: standby.signal, and the connection appended to
// postgresql.auto.conf, where a later line wins over an earlier one. It runs
// as the postgres account.
func runStandby(req PGBackupRequest, stdin io.Reader) error {
	if req.Standby == nil {
		return errors.New("no data directory named")
	}
	pw, err := io.ReadAll(io.LimitReader(stdin, 256))
	if err != nil || len(bytes.TrimSpace(pw)) == 0 {
		return errors.New("no replication password")
	}
	s := *req.Standby
	ci, err := withConninfo(s.Conninfo, map[string]string{"password": string(bytes.TrimSpace(pw))})
	if err != nil {
		return err
	}
	s.Conninfo = ci
	return writeStandby(s)
}

func writeStandby(s ClusterStandby) error {
	if !filepath.IsAbs(s.DataDir) || filepath.Clean(s.DataDir) != s.DataDir || s.DataDir == "/" {
		return errors.New("not a data directory: " + s.DataDir)
	}
	if !tunnel.ValidClusterSlot(s.Slot) {
		return errors.New("not a replica slot Argus made: " + s.Slot)
	}
	if _, err := os.Stat(filepath.Join(s.DataDir, "postmaster.pid")); err == nil {
		return errors.New("Postgres is still running from " + s.DataDir)
	}
	if _, err := parseConninfo(s.Conninfo); err != nil {
		return err
	}
	auto := filepath.Join(s.DataDir, "postgresql.auto.conf")
	f, err := os.OpenFile(auto, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	quote := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }
	_, werr := fmt.Fprintf(f, "# Argus: rejoined as a replica\nprimary_conninfo = %s\nprimary_slot_name = %s\nrecovery_target_timeline = 'latest'\n",
		quote(s.Conninfo), quote(s.Slot))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	return os.WriteFile(filepath.Join(s.DataDir, "standby.signal"), nil, 0o600)
}
