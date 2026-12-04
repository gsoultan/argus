package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Changing this server's hostname from the console (tunnel/hostname.go).

The daemon cannot write /etc from its sandbox, so it runs `argus-agent
hostname` as root through systemd-run, the request on stdin and the answer
on stdout, like the firewall questions. A plan changes nothing; a set
rewrites the lines of /etc/hosts that name the old name, sets the static
and running hostname, and, where cloud-init is installed, writes a drop-in
so the next boot does not put the old name back. If the name cannot be
set, /etc/hosts is put back as it was.

The agent itself goes on reporting under the name it was enrolled as
(identity.go), so nothing about its connection changes. That is why a set
is refused on an agent with no enrolled name: it names itself by the
machine's hostname, and renaming the machine would cut it off.
*/

// HostnameService is the name the control plane asks for.
const HostnameService = tunnel.HostnameService

// hostnameTimeout bounds one question, helper included.
const hostnameTimeout = 30 * time.Second

// cloudInitDropIn is the file written so cloud-init keeps the new name.
const cloudInitDropIn = "/etc/cloud/cloud.cfg.d/99-argus-hostname.cfg"

// HostnameConfig is what the hostname service needs.
type HostnameConfig struct {
	Verifier *tunnel.GrantVerifier
	Log      *slog.Logger
	// Executable is this program, run as root to read and change the name.
	Executable string
	// Enrolled is the name the agent was enrolled as (Identity); empty
	// refuses, because such an agent goes by the machine's hostname.
	Enrolled string
	// Change answers one question; nil runs the helper. Tests replace it.
	Change func(ctx context.Context, q tunnel.GrantHostname) tunnel.HostnameResult
}

// HostnameChange returns the hostname service.
func HostnameChange(cfg HostnameConfig) TunnelService {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	change := cfg.Change
	if change == nil {
		change = hostHostname(cfg.Executable)
	}
	return func(ctx context.Context, call *Call) {
		if call.GrantKeyErr != nil {
			call.Refuse(call.GrantKeyErr.Error())
			return
		}
		g, err := cfg.Verifier.Verify(call.GrantKey, call.Header.Grant)
		if err != nil {
			log.Warn("tunnel: refused a hostname question", "error", err)
			call.Refuse(err.Error())
			return
		}
		if !g.ForService(HostnameService) || g.Hostname == nil {
			log.Warn("tunnel: refused a hostname question on a grant for another service",
				"service", g.Service, "for", g.Email)
			call.Refuse(tunnel.ErrGrant{Reason: "it is not for the hostname"}.Error())
			return
		}
		q := *g.Hostname
		if err := q.Validate(); err != nil {
			call.Refuse(err.Error())
			return
		}
		if err := call.Accept(""); err != nil {
			return
		}
		var res tunnel.HostnameResult
		if cfg.Enrolled == "" {
			res = tunnel.HostnameResult{Error: "this agent was not enrolled with `argus-agent enroll`, so it goes by the " +
				"server's hostname and renaming the server would disconnect it; enroll it, then try again"}
		} else {
			cctx, cancel := context.WithTimeout(ctx, hostnameTimeout+15*time.Second)
			res = change(cctx, q)
			cancel()
		}
		if q.Op == tunnel.HostnameSet {
			// Renaming a server is a change on the host: the agent's own log
			// says who asked, whatever the control plane records.
			log.Warn("tunnel: hostname change asked", "from", res.Before, "to", q.Name,
				"ok", res.OK, "error", res.Error, "for", g.Email)
		} else {
			log.Info("tunnel: planned a hostname change", "to", q.Name, "ok", res.OK, "for", g.Email)
		}
		b, _ := json.Marshal(res)
		_ = tunnel.WriteFrame(call.Stream, tunnel.FrameHostnameResult, b)
		_ = call.Stream.Close()
	}
}

// hostHostname runs `argus-agent hostname` as root in a unit of its own.
func hostHostname(executable string) func(ctx context.Context, q tunnel.GrantHostname) tunnel.HostnameResult {
	return func(ctx context.Context, q tunnel.GrantHostname) tunnel.HostnameResult {
		switch {
		case runtime.GOOS != "linux":
			return tunnel.HostnameResult{Error: "the hostname is changed from the console on Linux servers only"}
		case os.Geteuid() != 0:
			return tunnel.HostnameResult{Error: "the agent is not running as root, so it cannot change the hostname"}
		case !hostSystemd():
			return tunnel.HostnameResult{Error: "this server does not run systemd, which changing the hostname from the console needs"}
		case executable == "":
			return tunnel.HostnameResult{Error: "the agent does not know where its own program is"}
		}
		in, err := json.Marshal(q)
		if err != nil {
			return tunnel.HostnameResult{Error: err.Error()}
		}
		cmd := exec.CommandContext(ctx, "systemd-run", "--pipe", "--wait", "--quiet", "--collect",
			"--service-type=exec", "--description=Argus hostname", executable, "hostname")
		var stdout, stderr bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(in), &stdout, &stderr
		if err := cmd.Run(); err != nil && stdout.Len() == 0 {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = err.Error()
			}
			return tunnel.HostnameResult{Error: "the hostname could not be changed: " + tail([]byte(msg), 400)}
		}
		var res tunnel.HostnameResult
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			return tunnel.HostnameResult{Error: "the helper's answer could not be read"}
		}
		return res
	}
}

// RunHostname is `argus-agent hostname`: one question on stdin, the answer
// on stdout. It runs as root, outside the daemon's sandbox.
func RunHostname(in io.Reader, out io.Writer) int {
	var q tunnel.GrantHostname
	if err := json.NewDecoder(io.LimitReader(in, 1<<12)).Decode(&q); err != nil {
		_ = json.NewEncoder(out).Encode(tunnel.HostnameResult{Error: "the request could not be read: " + err.Error()})
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), hostnameTimeout)
	defer cancel()
	_ = json.NewEncoder(out).Encode(hostnameDo(ctx, realHostnameHost(), q))
	return 0
}

// hostnameHost is the machine underneath; tests stand in for it.
type hostnameHost struct {
	// Root prefixes every path under /etc; "" on a real server.
	Root string
	// Kernel is the running hostname.
	Kernel func() (string, error)
	// SetKernel sets the running hostname, where hostnamectl is not used.
	SetKernel func(name string) error
	Run       runCmd
	LookPath  func(name string) bool
}

func realHostnameHost() hostnameHost {
	return hostnameHost{Kernel: os.Hostname, SetKernel: setKernelHostname, Run: execRun, LookPath: lookPath}
}

func (h hostnameHost) path(p string) string { return filepath.Join(h.Root, p) }

// hostnameDo answers one question, as root. Only the helper calls it.
func hostnameDo(ctx context.Context, h hostnameHost, q tunnel.GrantHostname) tunnel.HostnameResult {
	if err := q.Validate(); err != nil {
		return tunnel.HostnameResult{Error: err.Error()}
	}
	before, err := currentHostname(h)
	if err != nil {
		return tunnel.HostnameResult{Error: err.Error()}
	}
	res := tunnel.HostnameResult{Before: before}
	if q.Op == tunnel.HostnameSet && !strings.EqualFold(q.Expect, before) {
		res.Error = "the server is called " + before + " now, not " + q.Expect +
			"; someone renamed it since the plan was made. Nothing was changed; look again and retry"
		return res
	}
	if strings.EqualFold(before, q.Name) {
		res.Error = "the server is already called " + q.Name
		return res
	}

	hostsPath := h.path("/etc/hosts")
	hostsWas, err := os.ReadFile(hostsPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		res.Error = "/etc/hosts could not be read: " + err.Error()
		return res
	}
	hostsNow, lines := rewriteHosts(string(hostsWas), before, q.Name)
	res.Hosts = lines

	res.Tool = "/etc/hostname"
	if h.LookPath("hostnamectl") {
		res.Tool = "hostnamectl"
	}
	cloudInit := cloudInitInstalled(h)
	if cloudInit {
		res.CloudInit = cloudInitDropIn
	}
	res.Commands = hostnameCommands(res.Tool, q.Name, len(lines) > 0, cloudInit)
	if q.Op == tunnel.HostnamePlan {
		res.OK = true
		return res
	}

	// /etc/hosts first, so the new name resolves the moment it is the
	// server's name: sudo and anything else that looks itself up would
	// otherwise complain in between.
	if len(lines) > 0 {
		if err := writeLike(hostsPath, []byte(hostsNow)); err != nil {
			res.Error = "/etc/hosts could not be written: " + err.Error() + ". Nothing was changed"
			return res
		}
	}
	if err := setHostname(ctx, h, &res, q.Name); err != nil {
		res.Error = "the hostname could not be set: " + err.Error()
		if len(lines) > 0 {
			if perr := writeLike(hostsPath, hostsWas); perr != nil {
				res.Error += ". /etc/hosts could not be put back either (" + perr.Error() + "); it names " + q.Name + " now"
				return res
			}
			res.Error += ". /etc/hosts was put back as it was"
		}
		return res
	}
	if cloudInit {
		if err := writeCloudInit(h, q.Name); err != nil {
			// The server is renamed; only the next boot is at risk, so this is
			// said without undoing the rest.
			res.Warning = cloudInitDropIn +
				" could not be written (" + err.Error() + "), so cloud-init may put the old name back on the next boot"
		}
	}
	after, err := h.Kernel()
	if err != nil {
		res.Error = "the hostname was set, but reading it back failed: " + err.Error()
		return res
	}
	res.After = after
	if !strings.EqualFold(after, q.Name) {
		res.Error = "the hostname was set, but the server still calls itself " + after
		return res
	}
	res.OK = true
	return res
}

// currentHostname is the static name, from /etc/hostname, or the running
// one when there is none.
func currentHostname(h hostnameHost) (string, error) {
	b, err := os.ReadFile(h.path("/etc/hostname"))
	if err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
				return strings.ToLower(line), nil
			}
		}
	}
	k, kerr := h.Kernel()
	if kerr != nil {
		return "", errors.New("the server's hostname could not be read: " + kerr.Error())
	}
	return strings.ToLower(k), nil
}

// setHostname sets the static and running name.
func setHostname(ctx context.Context, h hostnameHost, res *tunnel.HostnameResult, name string) error {
	if res.Tool == "hostnamectl" {
		// --static --transient leaves a pretty name someone chose alone.
		_, err := h.Run(ctx, "hostnamectl", "set-hostname", "--static", "--transient", name)
		if err == nil {
			return nil
		}
		// hostnamed is not reachable, as in a container without D-Bus: do
		// what it would have done.
		res.Tool = "/etc/hostname"
		res.Commands = hostnameCommands(res.Tool, name, len(res.Hosts) > 0, res.CloudInit != "")
	}
	if err := writeLike(h.path("/etc/hostname"), []byte(name+"\n")); err != nil {
		return err
	}
	return h.SetKernel(name)
}

// hostnameCommands is what a person would type for the same change.
func hostnameCommands(tool, name string, hosts, cloudInit bool) []string {
	var cmds []string
	if hosts {
		cmds = append(cmds, "edit /etc/hosts as shown")
	}
	if tool == "hostnamectl" {
		cmds = append(cmds, "hostnamectl set-hostname --static --transient "+name)
	} else {
		cmds = append(cmds, "echo "+name+" > /etc/hostname", "hostname "+name)
	}
	if cloudInit {
		cmds = append(cmds, "write "+cloudInitDropIn+" (preserve_hostname: true)")
	}
	return cmds
}

// rewriteHosts renames old to name in the host names of /etc/hosts, and the
// old short name to the new short name where both are full names, leaving
// every address, comment and other line as it is. When nothing names the
// new name afterwards, it adds the line Debian's installer writes for the
// machine's own name, so it still resolves without DNS. It returns the new
// file and the lines that change.
func rewriteHosts(content, old, name string) (string, []tunnel.HostsLine) {
	renames := map[string]string{strings.ToLower(old): name}
	oldShort, newShort := tunnel.ShortHostname(old), tunnel.ShortHostname(name)
	if oldShort != old && newShort != name {
		renames[strings.ToLower(oldShort)] = newShort
	}
	for k := range renames {
		if k == "" || strings.HasPrefix(k, "localhost") {
			delete(renames, k)
		}
	}

	var changes []tunnel.HostsLine
	lines := strings.SplitAfter(content, "\n")
	named := false
	for i, raw := range lines {
		line := strings.TrimRight(raw, "\n")
		body, comment, hasComment := strings.Cut(line, "#")
		fields := strings.Fields(body)
		if len(fields) < 2 {
			continue
		}
		names, changed := renameHosts(fields[1:], renames)
		if hostsNames(names, name, newShort) {
			named = true
		}
		if !changed {
			continue
		}
		out := fields[0] + "\t" + strings.Join(names, " ")
		if hasComment {
			out += " #" + comment
		}
		changes = append(changes, tunnel.HostsLine{Before: line, After: out})
		lines[i] = out + raw[len(line):]
	}
	if named {
		return strings.Join(lines, ""), changes
	}
	add := "127.0.1.1\t" + name
	if newShort != name {
		add += " " + newShort
	}
	changes = append(changes, tunnel.HostsLine{After: add})
	out := strings.Join(lines, "")
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out + add + "\n", changes
}

// renameHosts renames the names in one line, dropping a name the line
// already holds so the line does not list it twice.
func renameHosts(names []string, renames map[string]string) ([]string, bool) {
	out := make([]string, 0, len(names))
	seen := map[string]bool{}
	changed := false
	for _, n := range names {
		if to, ok := renames[strings.ToLower(n)]; ok {
			n, changed = to, true
		}
		if seen[strings.ToLower(n)] {
			changed = true
			continue
		}
		seen[strings.ToLower(n)] = true
		out = append(out, n)
	}
	return out, changed
}

func hostsNames(names []string, want ...string) bool {
	for _, n := range names {
		for _, w := range want {
			if strings.EqualFold(n, w) {
				return true
			}
		}
	}
	return false
}

// cloudInitInstalled is whether cloud-init configures this server.
func cloudInitInstalled(h hostnameHost) bool {
	if fi, err := os.Stat(h.path("/etc/cloud/cloud.cfg")); err != nil || fi.IsDir() {
		return false
	}
	// Disabled by the file cloud-init itself honours.
	_, err := os.Stat(h.path("/etc/cloud/cloud-init.disabled"))
	return err != nil
}

// writeCloudInit tells cloud-init to keep the name. preserve_hostname stops
// its set_hostname and update_hostname modules; hostname and fqdn are what
// update_etc_hosts writes, for a server where it manages /etc/hosts.
func writeCloudInit(h hostnameHost, name string) error {
	var b strings.Builder
	b.WriteString("# Written by Argus when this server's hostname was changed from the console,\n")
	b.WriteString("# so cloud-init does not put the name from the cloud's metadata back on boot.\n")
	b.WriteString("preserve_hostname: true\n")
	fmt.Fprintf(&b, "hostname: %s\n", tunnel.ShortHostname(name))
	if strings.Contains(name, ".") {
		fmt.Fprintf(&b, "fqdn: %s\n", name)
	}
	p := h.path(cloudInitDropIn)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return writeLike(p, []byte(b.String()))
}

// writeLike replaces path through a file beside it, keeping the mode and
// owner of the file it replaces (0644 root for a new one), so a reader
// never sees half a file.
func writeLike(path string, data []byte) error {
	mode := os.FileMode(0o644)
	fi, statErr := os.Stat(path)
	if statErr == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".argus-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, mode); err != nil {
		return err
	}
	if statErr == nil {
		if err := chownLike(name, fi); err != nil {
			return err
		}
	}
	return os.Rename(name, path)
}
