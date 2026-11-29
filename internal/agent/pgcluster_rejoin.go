package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Rejoin: a former primary of a cluster, fenced (stopped) by Argus, becomes a
replica of the new primary. Like a clone it makes a replication password
here and sends only the verifier up; then:

 1. as it is: standby.signal and the new primary's connection into its data
    directory, and start it. After a clean switchover the new primary has
    everything this server wrote, and this server simply follows the new
    timeline. It starts as a standby, so it never takes a write.
 2. if it does not stream within rejoinWait (after a crash it may hold
    writes the new primary never got, and Postgres refuses to follow a
    timeline that forked before them), stop it and copy it afresh with
    pg_basebackup, the old data directory kept aside under
    .argus-before-rejoin-<time> for a person to look at and remove.

Until it streams, the lease file stays fenced, so the guard keeps a server
that somehow starts as a primary down. On success the file goes.
*/

const rejoinWait = 60 * time.Second

func (j *backupJob) rejoin(ctx context.Context) tunnel.BackupResult {
	r := *j.b.Replica
	ls := j.leases()
	file, ok := ls.read(j.b.Port)
	if !ok || !file.Fenced {
		return j.fail("reading", errors.New("Argus did not fence this server, so it will not rejoin it: only a former primary of a cluster rejoins"))
	}
	j.progress("reading", "this server's Postgres", -1)
	if p := ls.probe(ctx, file); p.Running && !p.InRecovery {
		return j.fail("reading", errors.New("this server's Postgres is running as a primary; Argus rejoins only a fenced one"))
	}
	if file.VersionNum/10000 != r.PrimaryVersion {
		return j.fail("reading", fmt.Errorf("this server runs Postgres %d and the new primary runs %d", file.VersionNum/10000, r.PrimaryVersion))
	}
	if file.Unit == "" || file.DataDir == "" {
		return j.fail("reading", errors.New("the lease file does not say this server's service and data directory"))
	}
	password, err := sessionPassword()
	if err != nil {
		return j.fail("password", err)
	}
	verifier, err := scramVerifier(password)
	if err != nil {
		return j.fail("password", err)
	}
	j.progress(tunnel.ReplicaStageVerifier, verifier, -1)
	j.flushProgress()
	select {
	case <-j.goOn:
	case <-ctx.Done():
		return j.fail(tunnel.ReplicaStageVerifier, errors.New("cancelled before the new primary was ready"))
	case <-time.After(verifierWait):
		return j.fail(tunnel.ReplicaStageVerifier, errors.New("the new primary was not ready in time"))
	}
	// Whatever happens next, it is fenced until it streams.
	j.progress("stopping", file.Unit, -1)
	if err := j.cfg.Units.run(ctx, "stop", file.Unit); err != nil {
		return j.fail("stopping", err)
	}

	// 1. As it is.
	ci := connPairs{{"user", r.Role()}, {"host", r.PrimaryHost}, {"port", strconv.Itoa(r.PrimaryPort)},
		{"application_name", r.Name}, {"sslmode", "prefer"}}.String()
	var out bytes.Buffer
	j.progress("following", "as it is, from "+r.PrimaryHost, -1)
	err = j.cfg.Tool(ctx, PGBackupRequest{Op: "standby", Socket: j.socket(), Port: j.b.Port, User: j.b.AdminUser,
		Standby: &ClusterStandby{DataDir: file.DataDir, Conninfo: ci, Slot: r.Slot()}}, strings.NewReader(password), &out, &out)
	if err == nil {
		if p, ok := j.startStandby(ctx, file); ok {
			_ = ls.remove(j.b.Port)
			return j.rejoined(p, file, "", 0)
		}
		j.progress("stopping", "it did not stream as it was; copying it afresh", -1)
		if err := j.cfg.Units.run(ctx, "stop", file.Unit); err != nil {
			return j.fail("stopping", err)
		}
	}

	// 2. Afresh.
	clone := &PGCloneRequest{DataDir: file.DataDir, Host: r.PrimaryHost, Port: r.PrimaryPort, Role: r.Role(),
		Slot: r.Slot(), Major: r.PrimaryVersion, Kept: file.DataDir + ".argus-before-rejoin-" + strconv.FormatInt(time.Now().Unix(), 10)}
	j.progress("copying", "from "+r.PrimaryHost, -1)
	began := time.Now()
	var errb bytes.Buffer
	out.Reset()
	err = j.cfg.Tool(ctx, PGBackupRequest{Op: "basebackup", Socket: j.socket(), Port: j.b.Port, User: j.b.AdminUser, Clone: clone},
		strings.NewReader(password), &out, &lineSink{buf: &errb, each: func(s string) { j.progress("", s, -1) }})
	if err != nil {
		return j.fail("copying", fmt.Errorf("%s; the server stays stopped and fenced", strings.TrimSpace(lastLine(errb.String())+" "+err.Error())))
	}
	copyMS := time.Since(began).Milliseconds()
	if p, ok := j.startStandby(ctx, file); ok {
		_ = ls.remove(j.b.Port)
		return j.rejoined(p, file, clone.Kept, copyMS)
	}
	_ = j.cfg.Units.run(context.WithoutCancel(ctx), "stop", file.Unit)
	return j.fail("checking", errors.New("the fresh copy started but did not stream from the new primary; it is stopped again"))
}

// startStandby lifts the fence for the guard, starts the service and waits
// for a standby that streams. The fence is put back if it does not.
func (j *backupJob) startStandby(ctx context.Context, file clusterLease) (tunnel.PGClusterProbe, bool) {
	ls := j.leases()
	j.progress("starting", file.Unit, -1)
	if err := j.cfg.Units.run(ctx, "start", file.Unit); err != nil {
		return tunnel.PGClusterProbe{Error: err.Error()}, false
	}
	deadline := time.Now().Add(rejoinWait)
	for {
		p := ls.probe(ctx, file)
		switch {
		case p.Running && !p.InRecovery:
			// Never: standby.signal is there. Stop it at once.
			_ = j.cfg.Units.run(context.WithoutCancel(ctx), "stop", file.Unit)
			return p, false
		case p.Running && p.Receiving:
			return p, true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return p, false
		}
		time.Sleep(2 * time.Second)
	}
}

func (j *backupJob) rejoined(p tunnel.PGClusterProbe, file clusterLease, kept string, copyMS int64) tunnel.BackupResult {
	b, _ := json.Marshal(tunnel.PGReplicaCloned{DataDir: file.DataDir, Kept: kept, Unit: file.Unit,
		Version: file.VersionNum, InRecovery: true, CopyMS: copyMS})
	return tunnel.BackupResult{OK: true, Replica: b, Cluster: &p}
}
