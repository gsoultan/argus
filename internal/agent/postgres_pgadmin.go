package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/caduceus"
	"github.com/gsoultan/caduceus/wire"
)

// PGAdminMain is `argus-agent pg-admin`: one request on stdin, one result on
// stdout. It signs in over the socket with peer authentication, so it only
// works as an account Postgres trusts that way.
func PGAdminMain(ctx context.Context, stdin io.Reader, stdout io.Writer) int {
	var req PGAdminRequest
	if err := json.NewDecoder(io.LimitReader(stdin, 1<<16)).Decode(&req); err != nil {
		_ = json.NewEncoder(stdout).Encode(PGAdminResult{Error: "bad request: " + err.Error()})
		return 2
	}
	res := pgAdminDial(ctx, req)
	_ = json.NewEncoder(stdout).Encode(res)
	if !res.OK {
		return 1
	}
	return 0
}

func pgAdminDial(ctx context.Context, req PGAdminRequest) PGAdminResult {
	// A socket directory, or the loopback address of a Postgres that listens
	// on TCP only; never another server.
	switch req.Socket {
	case "127.0.0.1", "::1", "localhost":
	default:
		if !strings.HasPrefix(req.Socket, "/") || strings.Contains(req.Socket, "..") {
			return PGAdminResult{Error: "the socket directory must be an absolute path"}
		}
	}
	user := req.AdminUser
	if user == "" {
		user = "postgres"
	}
	connect := func(ctx context.Context) (*caduceus.Conn, error) {
		cfg, err := wire.ParseConfig("")
		if err != nil {
			return nil, err
		}
		cfg.Host, cfg.Port, cfg.User, cfg.Database = req.Socket, uint16(req.Port), user, req.Database
		cfg.TLSConfig, cfg.Fallbacks, cfg.Password = nil, nil, ""
		cfg.RuntimeParams = map[string]string{"application_name": "argus-admin"}
		// A socket on this server answers at once or not at all.
		cfg.ConnectTimeout = 10 * time.Second
		return pgConnectConfig(ctx, cfg)
	}
	conn, err := connect(ctx)
	if err != nil {
		return PGAdminResult{Error: fmt.Sprintf("could not sign in to Postgres as %s over %s (port %s): %v",
			user, req.Socket, strconv.Itoa(req.Port), err)}
	}
	defer conn.Close(context.WithoutCancel(ctx))
	return RunPGAdmin(withAdminDial(ctx, redial(connect)), conn, req)
}

// redial is a sign-in that is closed again at once: proof the way is open.
func redial(connect func(context.Context) (*caduceus.Conn, error)) func(context.Context) error {
	return func(ctx context.Context) error {
		c, err := connect(ctx)
		if err != nil {
			return err
		}
		return c.Close(context.WithoutCancel(ctx))
	}
}

// DSNAdmin provisions with a superuser connection string instead of the
// helper. For tests, and for a server whose Postgres has no peer login.
func DSNAdmin(dsn func(database string) string) func(context.Context, PGAdminRequest) PGAdminResult {
	return func(ctx context.Context, req PGAdminRequest) PGAdminResult {
		conn, err := pgConnect(ctx, dsn(req.Database))
		if err != nil {
			return PGAdminResult{Error: err.Error()}
		}
		defer conn.Close(context.WithoutCancel(ctx))
		return RunPGAdmin(withAdminDial(ctx, redial(func(ctx context.Context) (*caduceus.Conn, error) {
			return pgConnect(ctx, dsn(req.Database))
		})), conn, req)
	}
}
