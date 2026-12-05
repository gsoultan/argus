package control

import (
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A MySQL grant of the whole database, or of the right to give it on, used
// to be asked for only where the database's changes wait, so on a database
// without approvals there was no one to ask.
func TestMakesDBOwnerMySQL(t *testing.T) {
	my := Database{Engine: tunnel.EngineMySQL}
	for _, c := range []struct {
		sql  string
		want bool
	}{
		{"GRANT ALL PRIVILEGES ON `shop`.* TO 'ana'@'%'", true},
		{"GRANT SELECT ON `shop`.`t` TO 'ana'@'%' WITH GRANT OPTION", true},
		{"GRANT 'r' TO 'ana'@'%' WITH ADMIN OPTION", true},
		{"GRANT SELECT ON `shop`.* TO 'ana'@'%'", false},
		{"GRANT ALL PRIVILEGES ON `shop`.`t` TO 'ana'@'%'", false},
	} {
		if got := makesDBOwner(my, []StatementItem{{SQL: c.sql}}); got != c.want {
			t.Errorf("%s: got %v", c.sql, got)
		}
	}
	if makesDBOwner(Database{Engine: tunnel.EnginePostgres}, []StatementItem{{SQL: "GRANT ALL PRIVILEGES ON `shop`.* TO 'a'@'%'"}}) {
		t.Error("Postgres is not read the MySQL way")
	}
}
