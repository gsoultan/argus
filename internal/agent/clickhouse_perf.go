package agent

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/gsoultan/caduceus/clickhouse"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The ClickHouse half of the Performance panel. The person's own user holds
grants on one database, and must never be given system.query_log, system.parts
across the server or its metrics (they show every database's statements), so
the agent reads them as the administrator it already signs in as for
sessions, with fixed statements only, and answers the tables the console's
analysis needs (web/src/lib/clickhousePerformance.ts). Read-only, not
recorded, DBA only: the control plane refuses it below DBA, and so does this
file against the signed grant.
*/

// chPerfRows caps each table.
const chPerfRows = 500

// chPerfMetrics are system.metrics and system.asynchronous_metrics values.
var chPerfMetrics = []string{
	"Query", "Merge", "PartMutation", "ReplicatedFetch", "TCPConnection", "HTTPConnection", "MemoryTracking",
	"BackgroundMergesAndMutationsPoolTask", "BackgroundMergesAndMutationsPoolSize", "DelayedInserts",
	"OSMemoryTotal", "OSMemoryAvailable", "MaxPartCountForPartition", "ReplicasMaxAbsoluteDelay", "ReplicasMaxQueueSize",
	"NumberOfDatabases", "NumberOfTables", "TotalPartsOfMergeTreeTables", "LoadAverage1", "NumberOfCPUCores", "Uptime",
}

// chPerfEvents are system.events counters, since the server started.
var chPerfEvents = []string{
	"Query", "SelectQuery", "InsertQuery", "FailedQuery", "FailedSelectQuery", "FailedInsertQuery",
	"DelayedInserts", "RejectedInserts", "DelayedInsertsMilliseconds", "InsertedRows", "MergedRows",
	"SelectedRows", "SelectedParts", "SelectedMarks", "QueryMemoryLimitExceeded", "ZooKeeperHardwareExceptions",
	"ReplicatedPartFailedFetches", "DistributedConnectionFailTry",
}

// chPerfSettings are settings and server settings the analysis compares
// against. A MergeTree setting is answered as merge_tree.<name>: some names
// (parts_to_delay_insert) are also obsolete query settings, always 0.
var chPerfSettings = []string{
	"max_memory_usage", "max_threads", "max_execution_time", "max_insert_block_size", "async_insert",
	"parts_to_delay_insert", "parts_to_throw_insert", "max_concurrent_queries", "max_server_memory_usage",
	"max_server_memory_usage_to_ram_ratio", "background_pool_size", "log_queries",
}

// perf answers clickhouse.perf for this session's database.
func (s *chSession) perf(ctx context.Context, req tunnel.PGRequest) error {
	fail := func(msg string) error { return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: msg}) }
	if s.db.Level != tunnel.LevelDBA {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Code: "42501",
			Error: "reading the server's performance statistics is DBA work; this session is at " + s.db.Level})
	}
	actx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	admin, err := s.f.admin(actx, s.db)
	if err != nil {
		return fail(err.Error())
	}
	defer admin.close()
	p := readClickHousePerf(actx, admin, s.db.Name)
	b, err := json.Marshal(p)
	if err != nil {
		return fail(err.Error())
	}
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
}

// readClickHousePerf runs the fixed reads for database db. Each failure is
// named in Missing; the rest still answer.
func readClickHousePerf(ctx context.Context, admin *chAdmin, db string) tunnel.ClickHousePerf {
	p := tunnel.ClickHousePerf{Version: admin.version, Metrics: map[string]string{}, Events: map[string]string{},
		Settings: map[string]string{}}
	dbArg := clickhouse.Named("db", db)
	table := func(name, q string, args ...any) *tunnel.PoolerTable {
		t, err := chTable(ctx, admin.conn, chPerfRows, q, args...)
		if err != nil {
			p.Missing = append(p.Missing, name+": "+chMessage(err))
			return nil
		}
		return t
	}
	pairs := func(name, q string, into map[string]string, names []string) {
		t := table(name, q, clickhouse.Named("names", names))
		if t == nil {
			return
		}
		for _, r := range t.Rows {
			if len(r) >= 2 {
				into[r[0]] = r[1]
			}
		}
	}
	if t := table("uptime", "SELECT uptime()"); t != nil && len(t.Rows) == 1 {
		p.Uptime, _ = strconv.ParseInt(t.Rows[0][0], 10, 64)
	}
	pairs("metrics", `SELECT metric, toString(value) FROM system.metrics WHERE has({names:Array(String)}, metric)
	UNION ALL SELECT metric, toString(value) FROM system.asynchronous_metrics WHERE has({names:Array(String)}, metric)`,
		p.Metrics, chPerfMetrics)
	pairs("events", `SELECT event, toString(value) FROM system.events WHERE has({names:Array(String)}, event)`,
		p.Events, chPerfEvents)
	pairs("settings", `SELECT name, value FROM system.settings WHERE has({names:Array(String)}, name)
	UNION ALL SELECT name, value FROM system.server_settings WHERE has({names:Array(String)}, name)
	UNION ALL SELECT concat('merge_tree.', name), value FROM system.merge_tree_settings WHERE has({names:Array(String)}, name)`,
		p.Settings, chPerfSettings)

	p.Queries = table("query_log", `SELECT
	  any(query) AS query, count() AS calls,
	  toUInt64(sum(query_duration_ms)) AS total_ms, toUInt64(avg(query_duration_ms)) AS avg_ms,
	  toUInt64(max(query_duration_ms)) AS max_ms,
	  sum(read_rows) AS read_rows, sum(read_bytes) AS read_bytes, sum(result_rows) AS result_rows,
	  sum(written_rows) AS written_rows, max(memory_usage) AS max_memory,
	  countIf(type != 'QueryFinish') AS failed, any(query_kind) AS kind,
	  toString(max(event_time)) AS last_seen
	FROM system.query_log
	WHERE event_date >= yesterday() AND event_time > now() - INTERVAL 1 DAY
	  AND type IN ('QueryFinish', 'ExceptionWhileProcessing')
	  AND has(databases, {db:String})
	GROUP BY normalized_query_hash
	ORDER BY total_ms DESC LIMIT 25`, dbArg)
	p.Tables = table("tables", `SELECT t.name AS table, t.engine AS engine,
	  toUInt64(ifNull(t.total_rows, 0)) AS rows, toUInt64(ifNull(t.total_bytes, 0)) AS bytes,
	  ifNull(pa.parts, 0) AS parts, ifNull(pa.partitions, 0) AS partitions,
	  ifNull(pa.compressed, 0) AS compressed, ifNull(pa.uncompressed, 0) AS uncompressed,
	  t.sorting_key AS sorting_key, t.primary_key AS primary_key, t.partition_key AS partition_key
	FROM system.tables t
	LEFT JOIN (SELECT table, count() AS parts, uniqExact(partition_id) AS partitions,
	    sum(data_compressed_bytes) AS compressed, sum(data_uncompressed_bytes) AS uncompressed
	  FROM system.parts WHERE active AND database = {db:String} GROUP BY table) pa ON pa.table = t.name
	WHERE t.database = {db:String} AND NOT t.is_temporary
	ORDER BY bytes DESC LIMIT 500`, dbArg)
	p.Partitions = table("partitions", `SELECT table, partition_id, count() AS parts, sum(rows) AS rows,
	  min(modification_time) AS oldest
	FROM system.parts WHERE active AND database = {db:String}
	GROUP BY table, partition_id ORDER BY parts DESC LIMIT 25`, dbArg)
	p.Merges = table("merges", `SELECT table, round(elapsed) AS elapsed_s, round(progress, 3) AS progress,
	  num_parts AS parts, total_size_bytes_compressed AS bytes, is_mutation
	FROM system.merges WHERE database = {db:String} ORDER BY elapsed DESC LIMIT 50`, dbArg)
	p.Mutations = table("mutations", `SELECT table, mutation_id, command, toString(create_time) AS created,
	  parts_to_do, is_done, latest_fail_reason AS fail_reason, toString(latest_fail_time) AS failed_at
	FROM system.mutations WHERE database = {db:String} AND NOT is_done ORDER BY create_time LIMIT 50`, dbArg)
	p.Replicas = table("replicas", `SELECT table, is_readonly, is_session_expired, absolute_delay, queue_size,
	  inserts_in_queue, merges_in_queue, total_replicas, active_replicas, last_queue_update_exception AS exception
	FROM system.replicas WHERE database = {db:String} LIMIT 500`, dbArg)
	p.Processes = table("processes", `SELECT user, count() AS queries, round(max(elapsed)) AS longest_s,
	  max(memory_usage) AS memory
	FROM system.processes GROUP BY user ORDER BY queries DESC LIMIT 50`)
	p.Disks = table("disks", `SELECT name, path, free_space, total_space FROM system.disks`)
	return p
}
