package tunnel

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

/*
Server settings a DBA may change. ALTER SYSTEM needs a superuser (or, from
Postgres 15, GRANT ALTER SYSTEM ON PARAMETER), which the DBA level role is
not, so the Tuning and Performance panels' changes refused with 42501. At
dba the agent's pg-admin helper, the server's postgres account, runs them
instead: ALTER SYSTEM SET for each, then pg_reload_conf().

Only the settings below. ALTER SYSTEM reaches every setting, and some of
them run programs (archive_command, restore_command), load code
(shared_preload_libraries), name files (ssl_*, hba_file) or decide who may
sign in; those stay with whoever runs the server. These are the memory,
write-ahead log, planner, parallelism, autovacuum, statistics and timeout
settings the panels advise on, each a number, a size, a time or a word.
*/

// AdminSettingsSet changes server settings (ALTER SYSTEM) and reloads.
const AdminSettingsSet = "settings.set"

// PGSettingChange is one setting for settings.set: a value, or Reset to
// put it back to postgresql.conf or the default.
type PGSettingChange struct {
	Name  string `json:"name"`
	Value string `json:"value,omitempty"`
	Reset bool   `json:"reset,omitempty"`
}

// PGSystemSettings are the settings settings.set may change.
var PGSystemSettings = []string{
	"autovacuum", "autovacuum_analyze_scale_factor", "autovacuum_max_workers", "autovacuum_naptime",
	"autovacuum_vacuum_cost_limit", "autovacuum_vacuum_scale_factor",
	"checkpoint_completion_target", "checkpoint_timeout",
	"default_statistics_target", "effective_cache_size", "effective_io_concurrency",
	"huge_pages", "idle_in_transaction_session_timeout", "jit",
	"log_min_duration_statement", "maintenance_work_mem", "max_connections",
	"max_parallel_maintenance_workers", "max_parallel_workers", "max_parallel_workers_per_gather",
	"max_wal_size", "max_worker_processes", "min_wal_size",
	"random_page_cost", "seq_page_cost", "shared_buffers", "statement_timeout",
	"track_activity_query_size", "track_io_timing", "wal_buffers", "work_mem",
}

// PGSystemSetting says settings.set may change name.
func PGSystemSetting(name string) bool { return slices.Contains(PGSystemSettings, name) }

// settingValue is a number, a size, a time or a word: 1459MB, 0.9, -1, 5min, on, try.
var settingValue = regexp.MustCompile(`^-?[A-Za-z0-9_.]{1,32}$`)

// PGSettingsSQL is what settings.set runs: one ALTER SYSTEM per setting,
// then a reload. The agent runs it and the control plane asks for approval
// of the same text, so both build it here.
func PGSettingsSQL(changes []PGSettingChange) ([]string, error) {
	if len(changes) == 0 {
		return nil, errors.New("name at least one setting")
	}
	seen := map[string]bool{}
	var out []string
	for _, c := range changes {
		if !PGSystemSetting(c.Name) {
			return nil, fmt.Errorf("Argus does not change %q; change it as a superuser on the server", c.Name)
		}
		if seen[c.Name] {
			return nil, fmt.Errorf("%s is named twice", c.Name)
		}
		seen[c.Name] = true
		if c.Reset {
			out = append(out, "ALTER SYSTEM RESET "+c.Name)
			continue
		}
		if !settingValue.MatchString(c.Value) {
			return nil, fmt.Errorf("%q is not a value for %s", c.Value, c.Name)
		}
		out = append(out, "ALTER SYSTEM SET "+c.Name+" = '"+c.Value+"'")
	}
	return append(out, "SELECT pg_reload_conf()"), nil
}

// PGSettingsText is the text an approval of settings.set is asked for, and
// what the agent records.
func PGSettingsText(op *PGAdminOp) (string, error) {
	if op == nil || op.Kind != AdminSettingsSet {
		return "", errors.New("not a settings change")
	}
	stmts, err := PGSettingsSQL(op.Settings)
	if err != nil {
		return "", err
	}
	return strings.Join(stmts, ";\n"), nil
}
