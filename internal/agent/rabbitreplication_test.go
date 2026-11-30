//go:build !windows

package agent

import (
	"encoding/json"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// The replication read is browsing: a reader gets it, unrecorded. A reader
// has no monitoring tag, so RabbitMQ refuses the node list; that used to be
// the kind of refusal that failed a whole answer, and here it must only
// leave the nodes out, since the console works the cluster out from the
// queues' members.
func TestRabbitReplicationAtRead(t *testing.T) {
	f := newFakeRabbit()
	srv := f.server(t)
	dir := t.TempDir()
	svc := RabbitMQ(RabbitConfig{StoreConfig: StoreConfig{Verifier: &tunnel.GrantVerifier{Host: "cache-01"},
		RecordDir: dir}, Ctl: f.ctl})
	read, err := openRabbit(t, svc, srv, tunnel.LevelRead, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer read.close()
	a := read.ask(tunnel.StoreRequest{Op: tunnel.RabbitOpReplication})
	if a.Type != "result" {
		t.Fatalf("replication: %+v", a)
	}
	b, _ := json.Marshal(a.Data)
	var got struct {
		Nodes  []any `json:"nodes"`
		Queues []struct {
			Name string `json:"name"`
		} `json:"queues"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Nodes != nil || len(got.Queues) != 1 || got.Queues[0].Name != "orders" {
		t.Fatalf("answer: %s", b)
	}
	for _, r := range read.rec {
		if r.Kind == "stmt" {
			t.Fatalf("a browse was recorded: %+v", r)
		}
	}
	if !tunnel.RabbitOpAllowed(tunnel.RabbitOpReplication, tunnel.LevelRead) {
		t.Fatal("a reader may not read replication")
	}
}
