package tunnel

import (
	"strings"
	"testing"
)

func TestMoMaintText(t *testing.T) {
	coll := MaintTarget{Schema: "shop", Table: "orders"}
	cases := []struct {
		kind string
		t    MaintTarget
		opts map[string]string
		want string
		err  string
	}{
		{MaintMoValidate, coll, nil, `db.getSiblingDB("shop").runCommand({ validate: "orders", background: true })`, ""},
		{MaintMoCompact, coll, nil, `db.getSiblingDB("shop").runCommand({ compact: "orders" }) // on each secondary in turn, or the standalone server`, ""},
		// The step down is in what is approved, not something the agent
		// adds on its own.
		{MaintMoCompactPrimary, coll, nil, "db.adminCommand({ replSetStepDown: 60 })\n" +
			`db.getSiblingDB("shop").runCommand({ compact: "orders" }) // on the old primary, once it is a secondary`, ""},
		{MaintMoRebuildIndex, MaintTarget{Schema: "shop", Table: "orders", Index: "status_1"}, nil,
			`db.getSiblingDB("shop").runCommand({ dropIndexes: "orders", index: "status_1" })` + "\n" +
				`db.getSiblingDB("shop").runCommand({ createIndexes: "orders", indexes: [/* its definition, as it was */] })`, ""},
		{MaintMoPlanCacheClear, coll, nil, `db.getSiblingDB("shop").runCommand({ planCacheClear: "orders" })`, ""},
		// A name that would end the string is escaped, never run.
		{MaintMoValidate, MaintTarget{Schema: "shop", Table: `x" }); db.dropDatabase(); ({ "`}, nil,
			`db.getSiblingDB("shop").runCommand({ validate: "x\" }); db.dropDatabase(); ({ \"", background: true })`, ""},
		{MaintMoRebuildIndex, coll, nil, "", "name the index"},
		{MaintMoRebuildIndex, MaintTarget{Schema: "shop", Table: "orders", Index: "_id_"}, nil, "", "cannot be dropped"},
		{MaintMoValidate, MaintTarget{Schema: "shop", Table: "orders", Index: "status_1"}, nil, "", "not an index"},
		{MaintMoValidate, MaintTarget{Schema: "shop"}, nil, "", "name the collection"},
		{MaintMoValidate, MaintTarget{Table: "orders"}, nil, "", "name the database"},
		{MaintMoValidate, MaintTarget{Schema: "admin", Table: "users"}, nil, "", "not a database"},
		{MaintMoValidate, MaintTarget{Schema: "shop", Table: "system.views"}, nil, "", "MongoDB's own"},
		{MaintMoValidate, MaintTarget{Schema: "shop", Table: "a$b"}, nil, "", "not a collection"},
		{MaintMoCompact, coll, map[string]string{"force": "true"}, "", "takes no options"},
	}
	for _, c := range cases {
		got, err := MaintText(c.kind, c.t, c.opts)
		switch {
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%s %v %v: error %v, want one saying %q", c.kind, c.t, c.opts, err, c.err)
		case c.err == "" && err != nil:
			t.Errorf("%s %v %v: %v", c.kind, c.t, c.opts, err)
		case got != c.want:
			t.Errorf("%s %v %v:\n got %q\nwant %q", c.kind, c.t, c.opts, got, c.want)
		}
	}
}

func TestMoMaintWeightAndGrant(t *testing.T) {
	for kind, want := range map[string]string{
		MaintMoValidate: MaintLight, MaintMoPlanCacheClear: MaintLight, MaintMoCompact: MaintHeavy,
		MaintMoCompactPrimary: MaintLocks, MaintMoRebuildIndex: MaintDrops,
	} {
		if got := MaintWeight(kind); got != want {
			t.Errorf("%s: weight %q, want %q", kind, got, want)
		}
		if MaintEngine(kind) != EngineMongoDB {
			t.Errorf("%s: engine %q", kind, MaintEngine(kind))
		}
	}
	g := &GrantMaint{RunID: "0b3f5c1e-0000-4000-8000-000000000001", Kind: MaintMoCompact, Target: MaintTarget{Schema: "shop", Table: "orders"}}
	if err := g.Validate(EngineMongoDB); err != nil {
		t.Fatal(err)
	}
	if err := g.Validate(EngineMySQL); err == nil {
		t.Fatal("a MongoDB kind was granted on MySQL")
	}
	for _, job := range []string{BackupJobMaint, BackupJobMaintSurvey} {
		b := &GrantBackup{Job: job, Engine: EngineMongoDB, Host: "127.0.0.1", Port: 27017, Name: "shop"}
		if job == BackupJobMaint {
			b.Maint = g
		}
		if err := b.Validate(); err != nil {
			t.Fatalf("%s: %v", job, err)
		}
	}
	// MongoDB backups used not to exist; they do now, full ones only, and
	// MongoDB keeps no renamed copy for a drop job to remove.
	if err := (&GrantBackup{Job: BackupJobDrop, Engine: EngineMongoDB, Host: "127.0.0.1", Port: 27017, Name: "shop"}).Validate(); err == nil {
		t.Fatal("a MongoDB drop was granted")
	}
}
