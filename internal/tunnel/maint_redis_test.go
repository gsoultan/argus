package tunnel

import (
	"strings"
	"testing"
)

func TestRDMaintText(t *testing.T) {
	cases := []struct {
		kind string
		t    MaintTarget
		opts map[string]string
		want string
		err  string
	}{
		{MaintRDAOFRewrite, MaintTarget{}, nil, "BGREWRITEAOF", ""},
		{MaintRDMemoryPurge, MaintTarget{}, nil, "MEMORY PURGE", ""},
		{MaintRDDefrag, MaintTarget{}, nil,
			"CONFIG SET activedefrag yes\nCONFIG SET activedefrag no  # once Redis finds nothing more to move, or after 30 minutes", ""},
		{MaintRDDefrag, MaintTarget{}, map[string]string{"maxMinutes": "45"},
			"CONFIG SET activedefrag yes\nCONFIG SET activedefrag no  # once Redis finds nothing more to move, or after 45 minutes", ""},
		{MaintRDDefrag, MaintTarget{}, map[string]string{"maxMinutes": "0"}, "", "1 to 240 minutes"},
		{MaintRDDefrag, MaintTarget{}, map[string]string{"maxMinutes": "241"}, "", "1 to 240 minutes"},
		{MaintRDDefrag, MaintTarget{}, map[string]string{"maxMinutes": "5 m"}, "", "1 to 240 minutes"},
		{MaintRDAOFRewrite, MaintTarget{}, map[string]string{"maxMinutes": "5"}, "", "takes no maxMinutes option"},
		// The whole server's: a target would suggest it were one db's.
		{MaintRDMemoryPurge, MaintTarget{Schema: "0"}, nil, "", "whole server"},
		{MaintRDAOFRewrite, MaintTarget{Table: "k"}, nil, "", "whole server"},
	}
	for _, c := range cases {
		got, err := MaintText(c.kind, c.t, c.opts)
		switch {
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%s %v %v: error %v, want one saying %q", c.kind, c.t, c.opts, err, c.err)
		case c.err == "" && err != nil:
			t.Errorf("%s %v %v: %v", c.kind, c.t, c.opts, err)
		case c.err == "" && got != c.want:
			t.Errorf("%s %v %v:\n got %q\nwant %q", c.kind, c.t, c.opts, got, c.want)
		}
	}
}

func TestRDMaintWeightAndGrant(t *testing.T) {
	for kind, want := range map[string]string{
		MaintRDMemoryPurge: MaintLight, MaintRDAOFRewrite: MaintHeavy, MaintRDDefrag: MaintHeavy,
	} {
		if got := MaintWeight(kind); got != want {
			t.Errorf("%s weighs %q, want %q", kind, got, want)
		}
		if MaintEngine(kind) != EngineRedis {
			t.Errorf("%s is for %q", kind, MaintEngine(kind))
		}
	}
	g := func(job string) *GrantBackup {
		b := &GrantBackup{Job: job, Engine: EngineRedis, Host: "127.0.0.1", Port: 6379, Name: "0",
			ConfigPath: "/etc/valkey/valkey.conf"}
		if job == BackupJobMaint {
			b.Maint = &GrantMaint{RunID: "0b6c1f2e-7a3d-4c55-9e1a-2f4b6d8e0a1c", Kind: MaintRDAOFRewrite}
		}
		return b
	}
	for _, job := range []string{BackupJobMaint, BackupJobMaintSurvey} {
		if err := g(job).Validate(); err != nil {
			t.Errorf("a Redis %s grant: %v", job, err)
		}
	}
	for _, c := range []struct {
		f    func(*GrantBackup)
		want string
	}{
		{func(b *GrantBackup) { b.Job = BackupJobDump }, "Redis has no dump job"},
		{func(b *GrantBackup) { b.Name = "cache" }, "not a database name"},
		{func(b *GrantBackup) { b.ConfigPath = "/etc/shadow" }, "not a redis.conf"},
		{func(b *GrantBackup) { b.Maint.Kind = MaintMoValidate }, "mo.validate is not for redis"},
		{func(b *GrantBackup) { b.Maint.Target = MaintTarget{Schema: "0"} }, "whole server"},
	} {
		b := g(BackupJobMaint)
		c.f(b)
		if err := b.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v, want %q", err, c.want)
		}
	}
	if !RdDoctorIssues("Sam, I detected a few issues in this Redis instance memory implants:\n\n * High total RSS") {
		t.Error("the doctor's issues are not seen")
	}
	for _, ok := range []string{
		"Hi Sam, I can't find any memory issue in your instance. I can only account for what occurs on this base.",
		"Hi Sam, this instance is empty or is using very little memory, my issues detector can't be used in these conditions. Please, leave for your mission on Earth and fill it with some data. The new Sam and I will be back to our programming as soon as I finished rebooting.",
	} {
		if RdDoctorIssues(ok) {
			t.Errorf("%q is read as issues", ok)
		}
	}
}
