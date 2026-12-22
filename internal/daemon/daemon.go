// Package daemon is snowglobe's orchestrator: one process per host that keeps templates (a site
// restored once, by a snowglobe-vm fork server) and the machines forked from them, and serves an
// HTTP/JSON API to create, list, run jobs on and remove them, on a Unix socket (and on TCP with a
// token when asked). Machines' ports are forwarded by the daemon itself: a forked machine's
// sandbox binds no TCP port, so each connection goes in through its control socket.
//
// The daemon's state is written to state.json as it changes. Nothing it starts outlives it: it
// stops its template servers, machines and builds as it stops, and if it dies they stop
// themselves, each holding its lifeline (package lifeline). A daemon started again starts its
// templates again from their sites, and its services' replicas; machines are not brought back.
package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Template is a site restored once by a fork server, for machines to be forked from.
type Template struct {
	Name string `json:"name"`
	Site string `json:"site"`
	// The fork server: its process (its own process group) and socket
	Pid    int    `json:"pid"`
	Server string `json:"server"`
	// Where its machines' sockets go (beside the server's) and its jobs' workspaces
	SocketDir string `json:"socket_dir"`
	JobsRoot  string `json:"jobs_root"`
	Log       string `json:"log"`
	// Its log's line saying it is ready: how long the restore took, what was compiled
	Ready string `json:"ready"`
	// The snowglobe-vm running it, for exec and attach on its machines
	VM          string `json:"vm"`
	MaxMachines int    `json:"max_machines"`
	// The snapshot it was made of, if any (else the site's own state)
	Snapshot string `json:"snapshot,omitempty"`
	// How long it may serve no machine before its server stops (0: never), and whether it has:
	// asleep, it starts again on its next use
	Idle   Duration `json:"idle,omitempty"`
	Asleep bool     `json:"asleep,omitempty"`
	// Its machines may reach the host's loopback and private addresses (--allow-private)
	AllowPrivate bool `json:"allow_private,omitempty"`
	// Where its machines' connections may go (AddTemplate.Egress)
	Egress string            `json:"egress,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
	// The health check its services and machines have when they set none of their own
	Health  *Health   `json:"health,omitempty"`
	Started time.Time `json:"started"`
	// What it restores from holds on disk: its snapshot's file, or its site's directory (a
	// template made of a snapshot holds the snapshot's bytes, not more of its own)
	SizeBytes int64 `json:"size_bytes"`
	// The trusted commands its site's JIT profile learned from before it started
	// (AddTemplate.Warm)
	Warm []string `json:"warm,omitempty"`
	// Commands each of its machines runs as it comes up (AddTemplate.Start)
	Start []StartCommand `json:"start,omitempty"`
	// Each of its machines starts the site's app again as it comes up (AddTemplate.RestartApp)
	RestartApp bool `json:"restart_app,omitempty"`
}

// StartCommand is one of a template's start commands, with its time (DefaultStartTimeout if 0).
type StartCommand struct {
	Cmd     string   `json:"cmd"`
	Timeout Duration `json:"timeout,omitempty"`
}

// DefaultStartTimeout is a start command's time when it gives none.
const DefaultStartTimeout = 2 * time.Minute

// Machine is a machine forked from a template, lasting until it is removed.
type Machine struct {
	Name     string            `json:"name"`
	Template string            `json:"template"`
	Pid      int               `json:"pid"`
	Socket   string            `json:"socket"`
	Ports    []Port            `json:"ports,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
	// The snapshot it started from, if any
	Snapshot string    `json:"snapshot,omitempty"`
	Created  time.Time `json:"created"`
	// When it stops, whatever it is doing (up --ttl)
	Expires *time.Time `json:"expires,omitempty"`
	// Its network, if it asked for one of its own (Up.Egress; else its template's)
	Egress string `json:"egress,omitempty"`
	// Its own directory under its template's jobs root: all of the root its sandbox lets it
	// touch, where its snapshots are written ("" for a machine from before there was one)
	Dir string `json:"dir,omitempty"`
	// Its own health check (else its template's, if any), and how its checks are going (filled in
	// when it is listed)
	Health *Health        `json:"health,omitempty"`
	Checks *ReplicaHealth `json:"checks,omitempty"`
}

// Snapshot is a machine saved whole (RAM, CPUs, devices, the files its guest wrote): machines start
// from it again (up --snapshot), on any template of the same site, or a template is made of it.
type Snapshot struct {
	Name     string            `json:"name"`
	Site     string            `json:"site"`
	Template string            `json:"template"`
	Machine  string            `json:"machine"`
	Path     string            `json:"path"`
	Bytes    int64             `json:"bytes"`
	Ms       int64             `json:"ms"`
	Labels   map[string]string `json:"labels,omitempty"`
	Created  time.Time         `json:"created"`
	// What it holds on disk (its file, and its program's process beside it for a machine with
	// no kernel): what a storage quota counts
	SizeBytes int64 `json:"size_bytes"`
}

// Port is a host port the daemon forwards to a machine's guest port.
type Port struct {
	IP    string `json:"ip"`
	Host  int    `json:"host"`
	Guest int    `json:"guest"`
}

func (p Port) String() string {
	return fmt.Sprintf("%s:%d→%d", p.IP, p.Host, p.Guest)
}

// ParsePort reads "GUEST", "HOST:GUEST" or "IP:HOST:GUEST". The host side is 127.0.0.1 unless an
// address is given, and a host port of 0 (or none) is picked by the system.
func ParsePort(spec string) (Port, error) {
	parts := strings.Split(spec, ":")
	p := Port{IP: "127.0.0.1"}
	var err error
	bad := fmt.Errorf("port %q: GUEST, HOST:GUEST or IP:HOST:GUEST", spec)
	num := func(s string, zero bool) (int, error) {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 || n > 65535 || (n == 0 && !zero) {
			return 0, bad
		}
		return n, nil
	}
	switch len(parts) {
	case 1:
		p.Guest, err = num(parts[0], false)
	case 2:
		if p.Host, err = num(parts[0], true); err == nil {
			p.Guest, err = num(parts[1], false)
		}
	case 3:
		if net.ParseIP(parts[0]) == nil {
			return Port{}, bad
		}
		p.IP = parts[0]
		if p.Host, err = num(parts[1], true); err == nil {
			p.Guest, err = num(parts[2], false)
		}
	default:
		return Port{}, bad
	}
	return p, err
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)

// validName says whether name can name a template or machine: it becomes a socket's file name.
func validName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("name %q: 1 to 63 letters, digits, - or _, starting with a letter or digit", name)
	}
	return nil
}

// randomName is prefix with a few random characters, for what is not named.
func randomName(prefix string) string {
	b := make([]byte, 3)
	rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}

// Dir is where the daemon keeps its socket, state and templates' logs and jobs:
// $SNOWGLOBE_DAEMON_DIR, else the user cache's snowglobe/daemon.
func Dir() (string, error) {
	if d := os.Getenv("SNOWGLOBE_DAEMON_DIR"); d != "" {
		return d, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "snowglobe", "daemon"), nil
}

// SocketPath is the daemon's Unix socket.
func SocketPath() (string, error) {
	d, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "daemon.sock"), nil
}

// state is what the daemon writes to state.json.
type state struct {
	Templates   map[string]*Template   `json:"templates"`
	Machines    map[string]*Machine    `json:"machines"`
	Snapshots   map[string]*Snapshot   `json:"snapshots"`
	Services    map[string]*Service    `json:"services"`
	Links       map[string]*Link       `json:"links,omitempty"`
	Supervisors map[string]*Supervisor `json:"supervisors,omitempty"`
}

func emptyState() state {
	return state{Templates: map[string]*Template{}, Machines: map[string]*Machine{}, Snapshots: map[string]*Snapshot{}, Services: map[string]*Service{}, Links: map[string]*Link{}, Supervisors: map[string]*Supervisor{}}
}

// loadState is what an earlier daemon kept: nothing before the first, and an error for a file that
// can't be read or doesn't parse, so that it is never saved over (everything in it would be lost).
func loadState(path string) (state, error) {
	st := emptyState()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &st)
	}
	if err != nil {
		return st, fmt.Errorf("%s: %w (not overwritten: fix it, or move it aside to start with nothing)", path, err)
	}
	if st.Templates == nil {
		st.Templates = map[string]*Template{}
	}
	if st.Machines == nil {
		st.Machines = map[string]*Machine{}
	}
	if st.Snapshots == nil {
		st.Snapshots = map[string]*Snapshot{}
	}
	if st.Services == nil {
		st.Services = map[string]*Service{}
	}
	if st.Links == nil {
		st.Links = map[string]*Link{}
	}
	if st.Supervisors == nil {
		st.Supervisors = map[string]*Supervisor{}
	}
	return st, nil
}

func saveState(path string, st state) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := writeSynced(tmp, data); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// writeSynced writes data to path and to the disk before returning: renamed over the file it
// replaces, a crash leaves one or the other whole.
func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// apiError is an error with the HTTP status it answers with.
type apiError struct {
	status int
	msg    string
	// The daemon's mode, when it is what has the route off
	mode string
}

func (e *apiError) Error() string { return e.msg }

func errStatus(status int, format string, a ...any) error {
	return &apiError{status: status, msg: fmt.Sprintf(format, a...)}
}

// statusOf is the HTTP status an error answers with: its own, else 500.
func statusOf(err error) int {
	if a, ok := errors.AsType[*apiError](err); ok {
		return a.status
	}
	return 500
}

// Disabled says whether err is the daemon's mode having off what was asked for (a provider has no
// machines, say), and which mode that is.
func Disabled(err error) (string, bool) {
	var a *apiError
	if errors.As(err, &a) && a.mode != "" {
		return a.mode, true
	}
	return "", false
}

// ErrNotFound is the error the daemon answers with for what it doesn't have (NotFound says yes to
// it): for programs standing in for the daemon.
func ErrNotFound(what string) error { return errStatus(404, "no %s", what) }
