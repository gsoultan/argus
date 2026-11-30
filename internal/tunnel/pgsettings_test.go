package tunnel

import (
	"strings"
	"testing"
)

// track_io_timing was refused at DBA because ALTER SYSTEM needs a superuser;
// settings.set runs it as postgres, so it must build only the statements it
// means, for only the settings Argus changes, with values that cannot carry
// anything else into the statement.
func TestPGSettingsSQL(t *testing.T) {
	got, err := PGSettingsSQL([]PGSettingChange{{Name: "track_io_timing", Value: "on"}, {Name: "shared_buffers", Value: "1459MB"},
		{Name: "random_page_cost", Value: "1.1"}, {Name: "statement_timeout", Value: "-1"}, {Name: "work_mem", Reset: true}})
	if err != nil {
		t.Fatal(err)
	}
	want := "ALTER SYSTEM SET track_io_timing = 'on'|ALTER SYSTEM SET shared_buffers = '1459MB'|ALTER SYSTEM SET random_page_cost = '1.1'|" +
		"ALTER SYSTEM SET statement_timeout = '-1'|ALTER SYSTEM RESET work_mem|SELECT pg_reload_conf()"
	if strings.Join(got, "|") != want {
		t.Fatalf("got %q", got)
	}
	for _, bad := range [][]PGSettingChange{
		nil,
		{{Name: "archive_command", Value: "true"}},
		{{Name: "shared_preload_libraries", Value: "x"}},
		{{Name: "work_mem", Value: "4MB'; DROP TABLE t; --"}},
		{{Name: "work_mem", Value: ""}},
		{{Name: "work_mem", Value: "4MB"}, {Name: "work_mem", Value: "8MB"}},
		{{Name: "Work_Mem", Value: "4MB"}},
	} {
		if _, err := PGSettingsSQL(bad); err == nil {
			t.Errorf("%+v was not refused", bad)
		}
	}
	if !(&PGAdminOp{Kind: AdminSettingsSet}).Mutates() {
		t.Error("settings.set is not recorded as a change")
	}
}
