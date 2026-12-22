package control

import (
	"context"
	"fmt"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The "connections nearly full" alert.

When a Postgres server's ordinary slots are taken, every role but a
superuser is refused with 53300, Argus's people included (tunnel/pgconns.go).
The change capture watch reads every server every few minutes as the
server's postgres account, so it reads the connections too, and rings once,
for admins, when nine in ten of the ordinary slots are taken: early enough
to end what holds them before anyone is locked out. It closes when fewer
than eight in ten are, so a server hovering at the line rings once.

The alert says whether Argus's people have slots kept for them, and links to
the database's Connections panel, where both the ending and the keeping are.
*/

// watchConns rings or closes the alert for one reading; c is nil from an
// agent too old to read connections, and changes nothing then.
func (a *API) watchConns(ctx context.Context, key cdcKey, via Database, srv *CDCServer, c *tunnel.PGConnCount) {
	if c == nil {
		return
	}
	subject := connsSubject(key)
	switch {
	case c.NearlyFull() && !srv.ConnsAlerted:
		sev, title, detail := connsAlertText(*c, via.Hostname)
		a.raiseAlert(ctx, ConsoleAlert{Kind: AlertData, Severity: sev, Audience: AudienceAdmins,
			Title: title, Detail: detail, Link: "/databases/" + via.ID + "?panel=connections", Subject: subject})
		a.auditDB(ctx, "db.conns_nearly_full", "warning", "system", via.Hostname, title+". "+detail)
		srv.ConnsAlerted = true
	case c.Eased() && srv.ConnsAlerted:
		a.closeAlerts(ctx, subject, fmt.Sprintf("%d of %d connections are in use now", c.InUse, c.Ordinary()))
		srv.ConnsAlerted = false
	}
}

func connsSubject(key cdcKey) string {
	return "conns-full:" + key.AssetID + ":" + fmt.Sprint(key.Port)
}

// connsAlertText is the alert for a reading: critical when the ordinary
// slots are all taken, a warning before.
func connsAlertText(c tunnel.PGConnCount, host string) (severity, title, detail string) {
	o := c.Ordinary()
	severity, title = "warning", fmt.Sprintf("Postgres on %s is nearly out of connections", host)
	if c.InUse >= o {
		severity, title = "critical", fmt.Sprintf("Postgres on %s is out of connections", host)
	}
	detail = fmt.Sprintf("%d of the %d connections ordinary roles may open are in use (max_connections %d, %d kept for superusers",
		min(c.InUse, o), o, c.Max, c.SuperuserReserved)
	if c.Reserved > 0 {
		detail += fmt.Sprintf(", %d by reserved_connections", c.Reserved)
	}
	detail += "). When they are all taken, applications are refused, and so is everyone opening it through Argus. "
	switch {
	case c.ArgusKept():
		detail += "Argus's people still get in on the slots kept for them. "
	case c.VersionNum >= tunnel.PGReserveVersion:
		detail += "Keep a few slots for Argus in Connections so you can always get in. "
	default:
		detail += "A DBA can still open it through Argus, for Connections only. "
	}
	return severity, title, detail + "See what holds them, and end what should go, in Connections."
}
