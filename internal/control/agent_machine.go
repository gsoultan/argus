package control

import (
	"context"
	"net/http"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// machineQuiet is how long the machine holding a credential must have been
// silent before another may take it over. Heartbeats come every 30 seconds,
// so an original still running is never this quiet, and a server moved to new
// hardware, or restored onto it, is back within it.
const machineQuiet = 3 * time.Minute

type machineClaim int

const (
	// machineHolds is the machine the credential is in use on.
	machineHolds machineClaim = iota
	// machineMoved took over from a machine that had stopped reporting.
	machineMoved
	// machineCopy is a second machine while the first still reports.
	machineCopy
)

// claimMachine says whether a report from machine may use the credential
// whose secret hashes to hash, and keeps which machine that is. news is true
// when an administrator has not been told of it yet.
//
// Told apart by both running at once, not by the fingerprint changing alone:
// hardware is replaced and disks are restored, and refusing a server for that
// would drop it out of Argus.
func (s *Store) claimMachine(ctx context.Context, hash, machine string) (claim machineClaim, news bool, err error) {
	var held string
	var fresh, quiet bool
	if err := s.db(ctx).QueryRow(ctx, `
		SELECT COALESCE(machine, ''),
		       COALESCE(machine_seen_at > now() - interval '20 seconds', false),
		       COALESCE(machine_seen_at < now() - make_interval(secs => $2), true)
		  FROM agent_credentials WHERE secret_hash = $1 AND revoked_at IS NULL`,
		hash, machineQuiet.Seconds()).Scan(&held, &fresh, &quiet); err != nil {
		return machineHolds, false, err
	}
	switch {
	case held == machine && fresh:
		return machineHolds, false, nil
	case held == machine || held == "":
		_, err = s.db(ctx).Exec(ctx, `
			UPDATE agent_credentials SET machine = $2, machine_seen_at = now()
			 WHERE secret_hash = $1`, hash, machine)
		return machineHolds, false, err
	case quiet:
		tag, err := s.db(ctx).Exec(ctx, `
			UPDATE agent_credentials SET machine = $2, machine_seen_at = now()
			 WHERE secret_hash = $1 AND machine = $3`, hash, machine, held)
		if err != nil {
			return machineHolds, false, err
		}
		return machineMoved, tag.RowsAffected() > 0, nil
	}
	// Once a day: a clone retries every heartbeat.
	tag, err := s.db(ctx).Exec(ctx, `
		UPDATE agent_credentials SET machine_refused_at = now()
		 WHERE secret_hash = $1
		   AND (machine_refused_at IS NULL OR machine_refused_at < now() - interval '1 day')`, hash)
	if err != nil {
		return machineCopy, false, err
	}
	return machineCopy, tag.RowsAffected() > 0, nil
}

// copiedCredential is what a clone is told, in its journal.
func copiedCredential(host string) string {
	return "this server carries the credential of " + host + ", which another machine is " +
		"using: it looks cloned from it. Give it its own hostname, then enroll it with a " +
		"new token from Assets > Add a server (argus-agent enroll --force)"
}

// admitMachine refuses a clone's use of host's credential, and tells the
// administrators. A request naming no machine is from an agent too old to,
// and is let through as before.
func (a *API) admitMachine(r *http.Request, hash, host, machine string) bool {
	if machine == "" || len(machine) > 64 {
		return true
	}
	return a.admit(r.Context(), hash, host, machine, a.clientAddr(r))
}

// admitQUICMachine is admitMachine for a tunnel over QUIC, which has no
// request.
func (a *API) admitQUICMachine(ctx context.Context, sess tunnel.Session, hello tunnel.Hello, host string) bool {
	if hello.Machine == "" || len(hello.Machine) > 64 {
		return true
	}
	from := ""
	if addr := sess.RemoteAddr(); addr != nil {
		from = addr.String()
	}
	return a.admit(ctx, hashSecret(hello.Credential), host, hello.Machine, from)
}

func (a *API) admit(ctx context.Context, hash, host, machine, from string) bool {
	claim, news, err := a.store.claimMachine(ctx, hash, machine)
	if err != nil {
		// The credential itself was verified; losing clone detection for a
		// moment is better than refusing evidence.
		a.log.Error("cannot check which machine an agent is on", "host", host, "error", err)
		return true
	}
	if news {
		title, detail := host+" is reporting from a different machine",
			"Its agent's credential is now used from other hardware ("+from+"), "+
				"after the machine that held it stopped reporting. That is expected after a "+
				"restore or a move; if it was cloned instead, revoke the agent and enroll each server."
		if claim == machineCopy {
			title = "A copy of " + host + " tried to report"
			detail = "A second machine (" + from + ") is using " + host + "'s agent " +
				"credential, so it was cloned from it. The copy is refused and nothing from it " +
				"is mixed into " + host + ". To add it, give it its own hostname and enroll it " +
				"with a new token from Assets > Add a server."
		}
		a.log.Warn("agent credential used from a second machine", "host", host,
			"remote", from, "refused", claim == machineCopy)
		a.alertServer(ctx, "", title, detail)
	}
	return claim != machineCopy
}
