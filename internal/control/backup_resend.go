package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A backup whose agent's connection dropped. The agent goes on with the dump
// and keeps the file for a while (agent/backup_resend.go), so once it is
// connected again it is asked to send it, and a copy that was on its way
// goes on from where it was: nothing of a dump that took hours is done
// twice.

var (
	// resendPatience is how long an agent is waited for, each time it goes.
	resendPatience = 10 * time.Minute
	resendEvery    = 5 * time.Second
)

// maxResends bounds how often one backup's connection may drop.
const maxResends = 20

// agentLost is a job's stream that ended before the job did.
type agentLost struct{ err error }

func (e agentLost) Error() string {
	return "the agent went away before the job finished: " + e.err.Error()
}
func (e agentLost) Unwrap() error { return e.err }

// reopenForSend waits for db's agent to be back and has it send the backup
// gb was for. While it is back and still at the dump, there is no hurry.
func (a *API) reopenForSend(ctx context.Context, db Database, by string, gb tunnel.GrantBackup, n int64) (tunnel.Stream, error) {
	gb.Job = tunnel.BackupJobSend
	defer a.stillWorking(ctx, gb.BackupID, "uploading", "the connection to "+db.Hostname+" dropped: waiting for its agent, which goes on with the backup", n)()
	over := time.NewTimer(resendPatience)
	defer over.Stop()
	tick := time.NewTicker(resendEvery)
	defer tick.Stop()
	for {
		// A grant is for one use and short-lived.
		grant, _, err := a.backupGrant(ctx, by, db, gb)
		if err != nil {
			return nil, errors.New("could not sign the job's grant")
		}
		st, _, err := a.openBackupStream(ctx, db, grant)
		if err == nil {
			return st, nil
		}
		if strings.Contains(err.Error(), tunnel.BackupBusy) {
			over.Reset(resendPatience)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-over.C:
			return nil, fmt.Errorf("it was not back within %s: %w", resendPatience, err)
		}
	}
}
