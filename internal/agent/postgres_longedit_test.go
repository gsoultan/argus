//go:build !windows

package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A long value saved from the table editor fits the recording. The editor's
// UPDATE used to send the value it replaced back as well, to check nobody
// had changed the row since: a 160 KB jsonb document, sent twice and
// JSON-escaped in the recording line, came to more than one frame, so the
// save was refused with "split it into smaller statements" — advice nobody
// editing one cell can follow. The editor now checks a long value by its
// SHA-256 (web/src/lib/rowEdit.ts), which this proves Postgres computes the
// same way over the text the grid was sent.
func TestPostgresLongEditFitsTheRecording(t *testing.T) {
	dsn, _, _, _ := pgTest(t)
	superExec(t, dsn,
		"DROP TABLE IF EXISTS argus_t_rules",
		"CREATE TABLE argus_t_rules (id uuid PRIMARY KEY, rules jsonb)",
		"DROP ROLE IF EXISTS ana_sari")
	const id = "019ad43d-282e-73ec-964d-7e655b9fa89e"
	doc := func(tag string) string {
		var b strings.Builder
		b.WriteString("[")
		for i := 0; b.Len() < 160<<10; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `{"name": "%s_%d", "when": "Req.Unit.Trim() == \"DIGITAL\" && Req.Type == \"Staff\"", "salience": 100}`, tag, i)
		}
		b.WriteString("]")
		return b.String()
	}
	superExec(t, dsn, "INSERT INTO argus_t_rules VALUES ('"+id+"', '"+doc("old")+"')")
	// What the grid shows is jsonb's own text, not what was inserted.
	shown := superQuery(t, dsn, "SELECT rules::text FROM argus_t_rules")[0][0]
	next := doc("new")

	h := openPG(t, tunnel.LevelWrite, nil)
	sendBoth := "UPDATE public.argus_t_rules\nSET rules = CAST($1 AS jsonb)\nWHERE id = CAST($2 AS uuid)\n" +
		"  AND rules::text IS NOT DISTINCT FROM CAST($3 AS jsonb)::text\nRETURNING *"
	// Sent twice, the request alone is more than a frame: the control plane
	// refuses it before it reaches the agent.
	if b, _ := json.Marshal(tunnel.PGRequest{ID: 1, Op: "run", SQL: sendBoth, Params: []*string{&next, ptr(id), &shown}}); len(b) <= tunnel.MaxFrame {
		t.Fatalf("the value sent twice was expected not to fit a frame: %d bytes", len(b))
	}

	hashed := "UPDATE public.argus_t_rules\nSET rules = CAST($1 AS jsonb)\nWHERE id = CAST($2 AS uuid)\n" +
		"  AND encode(sha256(convert_to(rules::text, 'UTF8')), 'hex') = $3\nRETURNING *"
	stale := hex.EncodeToString(make([]byte, 32))
	if _, _, final := h.do(tunnel.PGRequest{ID: 2, Op: "run", SQL: hashed, Params: []*string{&next, ptr(id), &stale}}); final.Type != "done" || final.Rows != 0 {
		t.Fatalf("a row changed since it was shown must not be overwritten: %+v", final)
	}
	sum := sha256.Sum256([]byte(shown))
	hash := hex.EncodeToString(sum[:])
	if _, _, final := h.do(tunnel.PGRequest{ID: 3, Op: "run", SQL: hashed, Params: []*string{&next, ptr(id), &hash}}); final.Type != "done" || final.Rows != 1 {
		t.Fatalf("the long value was not saved: %+v", final)
	}
	if got := superQuery(t, dsn, "SELECT rules->0->>'name' FROM argus_t_rules")[0][0]; got != "new_0" {
		t.Fatalf("saved %q", got)
	}
	// Recorded whole: the statement and its new value are in the chain.
	var found bool
	for _, r := range h.rec {
		if r.Kind == "stmt" && r.Request == 3 && len(r.Params) == 3 && *r.Params[0] == next {
			found = true
		}
	}
	if !found {
		t.Fatal("the save is not in the recording with its value")
	}
	h.close()
}
