package tunnel

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

/*
MySQL and MariaDB's Integrity and Events panels, DBA only, answered by the
agent as the server's administrator against a fixed list.

mysql.integrity lists this schema's tables with their engine and size, and
mysql.check runs CHECK TABLE on some of them. CHECK TABLE only reads, but it
is gated like a change: on a large InnoDB table it can hold up other
threads, and when it meets a corrupt page the server exits on purpose to
stop the damage spreading (MySQL bug 10132). An approver should know that
before it runs on production. QUICK skips the scan for wrong row links,
which is faster and holds others up less.

mysql.events lists this schema's scheduled events and whether the event
scheduler runs at all; mysql.event.enable turns one on or off with ALTER
EVENT, which changes nothing else about it.
*/

const (
	AdminMySQLIntegrity   = "mysql.integrity"
	AdminMySQLCheck       = "mysql.check"
	AdminMySQLEvents      = "mysql.events"
	AdminMySQLEventEnable = "mysql.event.enable"
)

// MySQLCheckMax is how many tables one CHECK TABLE names.
const MySQLCheckMax = 100

// MySQLCheckSpec is what mysql.check checks.
type MySQLCheckSpec struct {
	Tables []string `json:"tables"`
	Quick  bool     `json:"quick,omitempty"`
}

// MySQLEventSpec is the event mysql.event.enable turns on or off.
type MySQLEventSpec struct {
	Event   string `json:"event"`
	Enabled bool   `json:"enabled"`
}

func myObjectName(n string) error {
	if n == "" || utf8.RuneCountInString(n) > 64 || strings.ContainsAny(n, "\x00\n\r") || strings.HasSuffix(n, " ") {
		return fmt.Errorf("%q is not a table or event name", n)
	}
	return nil
}

// MySQLCheckText is the CHECK TABLE a check runs, in this database.
func MySQLCheckText(c *MySQLCheckSpec, database string) (string, error) {
	if c == nil || len(c.Tables) == 0 {
		return "", errors.New("name the tables to check")
	}
	if len(c.Tables) > MySQLCheckMax {
		return "", fmt.Errorf("check at most %d tables at a time", MySQLCheckMax)
	}
	names := make([]string, len(c.Tables))
	for i, t := range c.Tables {
		if err := myObjectName(t); err != nil {
			return "", err
		}
		names[i] = MySQLIdent(database) + "." + MySQLIdent(t)
	}
	s := "CHECK TABLE " + strings.Join(names, ", ")
	if c.Quick {
		s += " QUICK"
	}
	return s, nil
}

// MySQLEventText is the ALTER EVENT an enable or disable runs.
func MySQLEventText(e *MySQLEventSpec, database string) (string, error) {
	if e == nil {
		return "", errors.New("which event?")
	}
	if err := myObjectName(e.Event); err != nil {
		return "", err
	}
	verb := "DISABLE"
	if e.Enabled {
		verb = "ENABLE"
	}
	return "ALTER EVENT " + MySQLIdent(database) + "." + MySQLIdent(e.Event) + " " + verb, nil
}

// MySQLTableHealth is one table mysql.integrity lists.
type MySQLTableHealth struct {
	Name   string `json:"name"`
	Engine string `json:"engine,omitempty"`
	Rows   int64  `json:"rows"`
	Bytes  int64  `json:"bytes"`
	// Kind is "table" or "view"; CHECK TABLE checks a view's references.
	Kind string `json:"kind"`
	// Checked is when CHECK TABLE last found it fine, where the engine
	// keeps that (MyISAM, Aria); InnoDB keeps none.
	Checked string `json:"checked,omitempty"`
	Updated string `json:"updated,omitempty"`
}

// MySQLIntegrity answers mysql.integrity.
type MySQLIntegrity struct {
	Tables []MySQLTableHealth `json:"tables"`
	// InnoDBChecksums is innodb_checksum_algorithm: how InnoDB notices a
	// damaged page when it reads one.
	InnoDBChecksums string `json:"innodbChecksums,omitempty"`
	Version         string `json:"version,omitempty"`
}

// MySQLCheckRow is one line of CHECK TABLE's answer.
type MySQLCheckRow struct {
	Table   string `json:"table"`
	MsgType string `json:"msgType"`
	Text    string `json:"text"`
}

// MySQLCheckResult answers mysql.check.
type MySQLCheckResult struct {
	SQL  string          `json:"sql"`
	Rows []MySQLCheckRow `json:"rows"`
	MS   int64           `json:"ms"`
}

// MySQLEvent is one scheduled event.
type MySQLEvent struct {
	Name    string `json:"name"`
	Definer string `json:"definer,omitempty"`
	// Status is ENABLED, DISABLED, or SLAVESIDE_DISABLED (a replica's copy).
	Status string `json:"status"`
	// Schedule is "every 1 DAY", or "at 2026-12-05 03:00:00" for once.
	Schedule string `json:"schedule"`
	Starts   string `json:"starts,omitempty"`
	Ends     string `json:"ends,omitempty"`
	LastRun  string `json:"lastRun,omitempty"`
	// OnCompletion PRESERVE keeps a one-time event after it runs.
	OnCompletion string `json:"onCompletion,omitempty"`
	Body         string `json:"body,omitempty"`
	Comment      string `json:"comment,omitempty"`
}

// MySQLEvents answers mysql.events.
type MySQLEvents struct {
	// Scheduler is @@event_scheduler: ON, OFF or DISABLED. Events run only
	// while it is ON.
	Scheduler string       `json:"scheduler"`
	Events    []MySQLEvent `json:"events"`
}
