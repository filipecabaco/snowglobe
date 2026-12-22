package daemon

import (
	"bufio"
	"context"
	"crypto/subtle"
	cryptotls "crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/filipecabaco/snowglobe/internal/control"
	"github.com/filipecabaco/snowglobe/internal/lifeline"
	"github.com/filipecabaco/snowglobe/internal/remote"
)

// Options configure a daemon.
type Options struct {
	// Dir holds its socket, state.json and the templates' logs and jobs (Dir())
	Dir string
	// VM is the snowglobe-vm that runs templates
	VM string
	// Listen, when set, also serves the API on this TCP address, to requests bearing Token
	Listen string
	Token  string
	// Memory, when set, is the most the template servers and machines may take together (bytes):
	// a machine that doesn't fit waits up to Wait (30 s) for room, then is refused
	Memory int64
	Wait   time.Duration
	// What a process costs the host (nil: processMemory); for tests
	memOf func(pid int) int64
	// Logf reports what the daemon does (nil: nothing)
	Logf func(format string, a ...any)
	// Snowglobe is the snowglobe command builds run (empty: this program)
	Snowglobe string
	// Routes, when set, adds routes of its own to the API (the fleet's, which this package can't
	// import)
	Routes func(Router)
	// Whether Docker can build here (nil: ask it); for tests
	dockerThere func() bool
	// What requests from another host may do
	Remote Policy
	// TLSCert and TLSKey, when set, serve the TCP API over TLS
	TLSCert, TLSKey string
	// Insecure lets the TCP API be plain HTTP on an address other hosts reach: the token and
	// everything else then cross the network in the clear
	Insecure bool
	// What it does (Mode's presets; zero: full), and the snowglobe it is, for GET /v1/version and
	// the cache keys of artifacts
	Features Features
	Version  string
	// The most the artifacts kept may take on disk together (bytes; 0: no bound): past it, those
	// used longest ago go
	CacheSize int64
	// The longest a build may run (0: as long as it takes), the largest build context it is sent
	// and the largest artifact it keeps (0: defaults)
	BuildTimeout time.Duration
	MaxContext   int64
	MaxArtifact  int64
	// An image reference's digest (nil: its registry's, or Docker's); for tests
	resolveImage func(ref string, remote bool) (string, error)
}

// Server is a running daemon.
type Server struct {
	o         Options
	statePath string

	mu sync.Mutex
	st state
	// The listeners forwarding each machine's ports, closed when it goes
	forwards map[string][]net.Listener
	// Services' ports and replicas' activity
	svc *services
	sup *supervisors
	// How often stopped machines and idle replicas are looked for (taken from reapEvery and
	// scaleEvery when it starts)
	reapEvery, scaleEvery time.Duration
	// Limits and lifecycle: admissions, templates waking and sleeping
	life *lifecycleState
	// What a process costs the host (processMemory; tests replace it)
	memOf func(pid int) int64
	// What happened, for /v1/events
	ev *events
	// Samples and counts, for /v1/metrics and /metrics; how often it samples (metricsEvery)
	meter        *meter
	metricsEvery time.Duration
	// Builds of sites, for /v1/builds
	builds *builds
	// Fire-and-forget runs, for /v1/runs
	runs *runs
	// Each machine's link sockets, by link, and whether it was given links (guarded by mu)
	linkSocks map[string]map[string]*linkSock
	linked    map[string]bool
	// Which set of links each machine was given last, of all there were
	linkGen map[string]uint64
	linkSeq uint64
	// Each machine's link channel, which its links' connections are asked for on (guarded by mu)
	linkers map[string]*net.UnixConn
	// Machine names being started: taken until they are up, or not (guarded by mu)
	starting map[string]bool
	// Snapshot names being saved: taken until they are kept, or not (guarded by mu)
	snapshotting map[string]bool
	// Machines being stopped on purpose: not dead to the reaper (nor to their supervisor)
	stopping map[string]bool
	// The process groups of the template servers it started and that still run (each with its
	// machines and jobs), and whether it is stopping: then it starts nothing more (guarded by mu)
	groups  map[int]bool
	closing bool
	// Templates that were running when the last daemon stopped, started again once it serves
	revive []string
	// Services whose host ports were busy as this one started, which Serve tries again (relisten)
	unheld []string
	// Stops Serve (the API's shutdown), and is closed once everything it started has stopped
	quit    context.CancelFunc
	stopped chan struct{}
}

// How long a template gets to restore, and a machine or server to go once asked
var (
	restoreTimeout = 2 * time.Minute
	stopGrace      = 5 * time.Second
	reapEvery      = 2 * time.Second
)

// New opens the daemon's directory. Nothing its last run started still runs: a daemon's servers
// and machines end with it, stopped as it stops, or by their lifeline if it dies. Templates that
// were running are started again from their sites once it serves (those asleep stay asleep);
// services hold their ports again and start their replicas as they would (Min of them at once);
// machines, replicas included, are forgotten. A server that a daemon from before lifelines left
// running is stopped, with its machines, so that nothing runs that this one doesn't know of.
func New(o Options) (*Server, error) {
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	if o.Features.Mode == "" {
		o.Features = modes["full"]
	}
	if o.MaxContext <= 0 {
		o.MaxContext = defaultMaxContext
	}
	if o.MaxArtifact <= 0 {
		o.MaxArtifact = defaultMaxArtifact
	}
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return nil, err
	}
	s := &Server{
		o: o, statePath: filepath.Join(o.Dir, "state.json"), forwards: map[string][]net.Listener{}, svc: newServices(), sup: newSupervisors(), reapEvery: reapEvery, scaleEvery: scaleEvery,
		life: newLifecycle(), memOf: processMemory, ev: newEvents(), meter: newMeter(), metricsEvery: metricsEvery, runs: newRuns(),
		linkSocks: map[string]map[string]*linkSock{}, linked: map[string]bool{}, linkGen: map[string]uint64{}, linkers: map[string]*net.UnixConn{}, starting: map[string]bool{}, snapshotting: map[string]bool{}, stopping: map[string]bool{}, groups: map[int]bool{}, stopped: make(chan struct{}),
	}
	if o.memOf != nil {
		s.memOf = o.memOf
	}
	if err := os.MkdirAll(filepath.Join(o.Dir, "builds"), 0o700); err != nil {
		return nil, err
	}
	s.builds = newBuilds(filepath.Join(o.Dir, "builds"))
	if s.o.Wait <= 0 {
		s.o.Wait = 30 * time.Second
	}
	// Before anything it left running is stopped: what the running one runs is not left over
	if sock := filepath.Join(o.Dir, "daemon.sock"); alreadyServing(sock) {
		return nil, fmt.Errorf("a daemon is running already on %s", sock)
	}
	st, err := loadState(s.statePath)
	if err != nil {
		return nil, err
	}
	s.st = st
	for name, m := range s.st.Machines {
		// Left running by a daemon from before lifelines: stopped
		if m.Pid > 0 && alive(m.Pid) && control.Alive(m.Socket) {
			o.Logf("machine %s: stopping what an earlier daemon left running (pid %d)", name, m.Pid)
			_ = syscall.Kill(m.Pid, syscall.SIGKILL)
		}
		_ = os.Remove(m.Socket)
		delete(s.st.Machines, name)
	}
	for name, t := range s.st.Templates {
		// Asleep: it starts on its next use
		if t.Asleep {
			continue
		}
		if t.Pid > 0 && alive(t.Pid) && control.Alive(t.Server) {
			o.Logf("template %s: stopping the server an earlier daemon left running (pid %d)", name, t.Pid)
			// Not our child: only while it still answers on its socket is it the server left
			stopGroups([]int{t.Pid}, nil, func(int) bool { return control.Alive(t.Server) })
		}
		if t.SocketDir != "" {
			_ = os.RemoveAll(t.SocketDir)
		}
		// A daemon without templates (--mode provider) keeps them as they are, for one with
		if !o.Features.Templates {
			continue
		}
		if _, err := os.Stat(filepath.Join(t.Site, "run.json")); err != nil {
			o.Logf("template %s: its site %s is gone", name, t.Site)
			delete(s.st.Templates, name)
			continue
		}
		// Asleep until Serve starts it again (or its first use does, whichever comes first)
		t.Pid, t.Server, t.SocketDir, t.Ready, t.Asleep = 0, "", "", "", true
		s.revive = append(s.revive, name)
	}
	sort.Strings(s.revive)
	// Services: their ports held again; their replicas start as they would
	for name, svc := range s.st.Services {
		if !o.Features.Services {
			break
		}
		if _, ok := s.st.Templates[svc.Template]; !ok {
			o.Logf("service %s: its template %s is gone", name, svc.Template)
			delete(s.st.Services, name)
			continue
		}
		if err := s.listenService(svc); err != nil {
			s.note("service.error", "service "+name, "%v: trying again until it is free", err)
			s.unheld = append(s.unheld, name)
		}
	}
	// Links: what they are from or to must still be there
	for name, l := range s.st.Links {
		if !o.Features.Links {
			break
		}
		if !s.has(l.FromKind, l.From) || !s.has(l.ToKind, l.To) {
			o.Logf("link %s: what it joined is gone", name)
			delete(s.st.Links, name)
		}
	}
	if err := saveState(s.statePath, s.st); err != nil {
		return nil, err
	}
	if o.Features.Links {
		s.relink()
	}
	return s, nil
}

// has says whether the daemon has kind name. Called with s.mu held, or before serving.
func (s *Server) has(kind, name string) bool {
	switch kind {
	case KindMachine:
		_, ok := s.st.Machines[name]
		return ok
	case KindTemplate:
		_, ok := s.st.Templates[name]
		return ok
	case KindService:
		_, ok := s.st.Services[name]
		return ok
	}
	return false
}

// Serve answers the API until ctx is done (or the API is asked to stop), then stops everything
// the daemon started (stopAll) before it returns.
func (s *Server) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.mu.Lock()
	s.quit = cancel
	s.mu.Unlock()
	sock := filepath.Join(s.o.Dir, "daemon.sock")
	if alreadyServing(sock) { //nolint:contextcheck // a one-second probe of the socket before serving, not cut short by ctx
		return fmt.Errorf("a daemon is running already on %s", sock)
	}
	_ = os.Remove(sock)
	unix, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", sock) //nolint:contextcheck // only the bind; ctx ending is what closes the listener, below
	if err != nil {
		return fmt.Errorf("%s: %w", sock, err)
	}
	_ = os.Chmod(sock, 0o600)
	// No write timeout: events, attach and build logs stream for as long as they are watched
	servers := []*http.Server{{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}}
	listeners := []net.Listener{unix}
	if s.o.Listen != "" {
		if s.o.Token == "" {
			_ = unix.Close()
			return errors.New("--listen needs a token (--token-file): the API runs commands on machines")
		}
		tls := s.o.TLSCert != "" || s.o.TLSKey != ""
		if tls && (s.o.TLSCert == "" || s.o.TLSKey == "") {
			_ = unix.Close()
			return errors.New("--tls-cert and --tls-key go together")
		}
		if !tls && !s.o.Insecure && !loopback(s.o.Listen) {
			_ = unix.Close()
			return fmt.Errorf("--listen %s reaches other hosts: serve it over TLS (--tls-cert and --tls-key), or say --insecure-listen to send the token in the clear", s.o.Listen)
		}
		tcp, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", s.o.Listen) //nolint:contextcheck // only the bind; ctx ending is what closes the listener, below
		if err != nil {
			_ = unix.Close()
			return err
		}
		if tls {
			cert, err := cryptotls.LoadX509KeyPair(s.o.TLSCert, s.o.TLSKey)
			if err != nil {
				_ = unix.Close()
				_ = tcp.Close()
				return fmt.Errorf("--tls-cert, --tls-key: %w", err)
			}
			tcp = cryptotls.NewListener(tcp, &cryptotls.Config{Certificates: []cryptotls.Certificate{cert}, MinVersion: cryptotls.VersionTLS12})
		}
		servers = append(servers, &http.Server{
			Handler: s.withToken(s.Handler()), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
			// (A request's body: a job's files, an upload, read as it comes; a slow sender is cut
			// off rather than held forever)
			ReadTimeout: 30 * time.Minute,
		})
		listeners = append(listeners, tcp)
		scheme := "http"
		if tls {
			scheme = "https"
		}
		s.o.Logf("serving the API on %s://%s (token required; requests from it held to the remote policy)", scheme, tcp.Addr())
	}
	s.o.Logf("serving the API on %s", sock)
	go s.reap(ctx)
	go s.scaler(ctx)
	go s.sampler(ctx)
	for _, name := range s.unheld {
		go s.relisten(ctx, name)
	}
	go s.reviveTemplates() //nolint:contextcheck // templates woken again are the daemon's, stopped by stopAll, not by ctx
	errs := make(chan error, len(servers))
	for i, srv := range servers {
		go func() { errs <- srv.Serve(listeners[i]) }()
	}
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	// No new connection; those open (a request to stop, waiting for it) are answered
	for _, l := range listeners {
		_ = l.Close()
	}
	_ = os.Remove(sock)
	s.mu.Lock()
	for _, ls := range s.forwards {
		for _, l := range ls {
			_ = l.Close()
		}
	}
	for _, mine := range s.linkSocks {
		for _, ls := range mine {
			_ = ls.ln.Close()
		}
	}
	for _, c := range s.linkers {
		_ = c.Close()
	}
	s.mu.Unlock()
	s.svc.mu.Lock()
	for _, ls := range s.svc.listeners {
		for _, l := range ls {
			_ = l.Close()
		}
	}
	s.svc.mu.Unlock()
	s.stopAll() //nolint:contextcheck // runs once ctx is done: it must not take it
	close(s.stopped)
	answered, done := context.WithTimeout(context.Background(), time.Second)
	defer done()
	for _, srv := range servers {
		_ = srv.Shutdown(answered) //nolint:contextcheck // ctx is done by now: the second to answer what is open is a fresh one
		_ = srv.Close()
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// reviveTemplates starts again the templates that were running when the last daemon stopped.
func (s *Server) reviveTemplates() {
	for _, name := range s.revive {
		_, done, err := s.awake(name)
		if err != nil {
			s.note("template.error", "template "+name, "starting it again: %v", err)
			continue
		}
		done()
	}
}

// stopAll stops everything the daemon started, as it stops: the replicas of services that keep
// their state are saved first (as when they scale to zero); builds are interrupted; then every
// template server's process group (the server, its machines and its jobs) and every build's gets
// a SIGTERM, up to stopGrace to go, then a SIGKILL. Their sockets go, and state.json says that
// nothing runs: templates, services, snapshots and links stay, for the next daemon to start again.
func (s *Server) stopAll() {
	s.mu.Lock()
	s.closing = true
	var keep []Service
	for _, svc := range s.st.Services {
		if svc.State == "keep" {
			keep = append(keep, *svc)
		}
	}
	s.mu.Unlock()
	for i := range keep {
		svc := &keep[i]
		replicas := s.replicas(svc.Name)
		for j := range replicas {
			m := &replicas[j]
			s.stopReplica(*svc, *m, true)
		}
	}

	s.builds.mu.Lock()
	var builds []int
	for id, b := range s.builds.all {
		if b.finished() {
			continue
		}
		now := time.Now()
		b.Status, b.Error, b.Ended = "interrupted", "the daemon stopped while it ran", &now
		s.builds.write(b)
		if p := s.builds.procs[id]; p != nil {
			builds = append(builds, p.Pid)
		}
	}
	s.builds.mu.Unlock()

	s.mu.Lock()
	var groups, machines []int
	for g := range s.groups {
		groups = append(groups, g)
	}
	for _, m := range s.st.Machines {
		machines = append(machines, m.Pid)
	}
	s.mu.Unlock()
	if n := len(groups) + len(builds); n > 0 {
		s.o.Logf("stopping %d template servers (%d machines) and %d builds", len(groups), len(machines), len(builds))
	}
	stopGroups(append(groups, builds...), machines, s.unreaped)
	// Reaped: each server by the goroutine that waits for it, each build by its own
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		s.mu.Lock()
		left := len(s.groups)
		s.mu.Unlock()
		if left == 0 {
			break
		}
	}

	s.mu.Lock()
	for _, t := range s.st.Templates {
		if t.SocketDir != "" {
			_ = os.RemoveAll(t.SocketDir)
		}
		t.Pid, t.Server, t.SocketDir, t.Ready = 0, "", "", ""
	}
	for name, m := range s.st.Machines {
		_ = os.Remove(m.Socket)
		delete(s.st.Machines, name)
	}
	s.save()
	s.mu.Unlock()
	s.note("daemon.stopped", "daemon", "stopped, and everything it started with it")
}

// unreaped says whether pid is a process this daemon started (a template server or a build) and
// has not yet waited for. Until it has, even a process that has exited is a zombie that keeps its
// pid, and so its process group's id, reserved: signalling it can reach nothing else.
func (s *Server) unreaped(pid int) bool {
	s.mu.Lock()
	ok := s.groups[pid]
	s.mu.Unlock()
	if ok {
		return true
	}
	s.builds.mu.Lock()
	defer s.builds.mu.Unlock()
	for _, p := range s.builds.procs {
		if p.Pid == pid {
			return true
		}
	}
	return false
}

// ForceStop is a second interrupt while the daemon stops: a SIGKILL, now, to every template server
// group and build still running (and the machines in state.json that still are). Safe because
// of the lifelines: whatever it doesn't reach ends with the daemon.
func (s *Server) ForceStop() {
	s.mu.Lock()
	var groups, machines []int
	for g := range s.groups {
		groups = append(groups, g)
	}
	for _, m := range s.st.Machines {
		machines = append(machines, m.Pid)
	}
	s.mu.Unlock()
	s.builds.mu.Lock()
	for _, p := range s.builds.procs {
		groups = append(groups, p.Pid)
	}
	s.builds.mu.Unlock()
	killNow(groups, machines, s.unreaped)
}

// stopGroups ends process groups and processes: a SIGTERM each, up to stopGrace for all of them
// to go, then a SIGKILL to what is left. A process group is signalled only while ours says its
// leader is still verifiably what was started (not reaped, so its id can't have been reused by
// anything else); a pid (a machine's, from state.json) only while it is still alive.
func stopGroups(groups, pids []int, ours func(pid int) bool) {
	for _, g := range groups {
		if ours(g) {
			killGroup(g, syscall.SIGTERM)
		}
	}
	for _, p := range pids {
		if alive(p) {
			_ = syscall.Kill(p, syscall.SIGTERM)
		}
	}
	left := func() bool {
		for _, g := range groups {
			if ours(g) && syscall.Kill(-g, 0) == nil {
				return true
			}
		}
		return slices.ContainsFunc(pids, alive)
	}
	for deadline := time.Now().Add(stopGrace); time.Now().Before(deadline) && left(); {
		time.Sleep(50 * time.Millisecond)
	}
	killNow(groups, pids, ours)
}

// killNow is stopGroups' last step, and ForceStop's: a SIGKILL to what is still ours.
func killNow(groups, pids []int, ours func(pid int) bool) {
	for _, g := range groups {
		if ours(g) {
			killGroup(g, syscall.SIGKILL)
		}
	}
	for _, p := range pids {
		if alive(p) {
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
	}
}

func alreadyServing(sock string) bool {
	c, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "unix", sock)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func alive(pid int) bool {
	return pid > 0 && syscall.Kill(pid, 0) == nil
}

func (s *Server) save() {
	if err := saveState(s.statePath, s.st); err != nil {
		s.o.Logf("state: %v", err)
	}
}

// --- templates

// AddTemplate is a request for a template.
type AddTemplate struct {
	// A built site: a directory, a tarball, a tarball URL or a deployed site's URL
	Site        string `json:"site"`
	Name        string `json:"name,omitempty"`
	MaxMachines int    `json:"max_machines,omitempty"`
	// How long it may serve no machine before its server stops (0: never); the next use starts it
	// again
	Idle   Duration          `json:"idle,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
	// A snapshot to restore instead of the site's own state (its site, unless Site says it)
	Snapshot string `json:"snapshot,omitempty"`
	// Its machines may reach the host's loopback and private addresses (--allow-private): another
	// template's service through a tcp:// tunnel, say
	AllowPrivate bool `json:"allow_private,omitempty"`
	// Where its machines' connections may go: "none" (only links and forwarded ports), "internet"
	// (public addresses), "private" (also the host's loopback and private ones); empty: as the
	// site was built (internet when it has a network), or private with AllowPrivate
	Egress string `json:"egress,omitempty"`
	// Commands run on the site before its server starts, each WarmRuns times (default 3), as
	// one-shot runs of their own: trusted, single-tenant work whose compiled code the site's JIT
	// profile learns, so the server (which only reads that profile) and every job it forks start
	// with it compiled. Not with Snapshot: a snapshot is one team's, and the profile is the site's
	Warm     []string `json:"warm,omitempty"`
	WarmRuns int      `json:"warm_runs,omitempty"`
	// The health check its services and machines have when they set none of their own
	Health *Health `json:"health,omitempty"`
	// Commands each of its machines runs, in order, as it comes up: after its links are set and
	// before it is handed to anyone (a service's connection, a fleet's next step). Each must
	// succeed in its time, or the machine goes. The place for a server: one a snapshot keeps
	// running is copied into every machine of it with the same memory, so with the same random
	// state (Math.random, OpenSSL's generator behind crypto.randomBytes, randomUUID's cache) and
	// the same "random" tokens, keys and ids in each; one started here draws its own, from the
	// guest kernel, which is reseeded at every restore
	Start []StartCommand `json:"start,omitempty"`
	// Each of its machines starts the site's app again as it comes up, before its start commands
	// (and after its links are set): the app a site's snapshot holds running (its Dockerfile's
	// command, a REPL, a server) is copied into every machine with its random state, and one
	// started again draws its own. Waited for until it prints the site's ready text
	RestartApp bool `json:"restart_app,omitempty"`
	// From another host (IsRemote): held to the daemon's Policy
	remote bool
}

// AddTemplate restores a site once, in a fork server of its own, for machines to be forked from.
func (s *Server) AddTemplate(req AddTemplate) (*Template, error) { //nolint:gocyclo // one request's validation and setup, step after step
	var snap *Snapshot
	if req.Snapshot != "" {
		s.mu.Lock()
		found, ok := s.st.Snapshots[req.Snapshot]
		s.mu.Unlock()
		if !ok {
			return nil, errStatus(404, "no snapshot called %s", req.Snapshot)
		}
		c := *found
		snap = &c
		if req.Site == "" {
			req.Site = snap.Site
		}
		if req.Name == "" {
			req.Name = snap.Name
		}
	}
	if req.remote && !s.o.Remote.Private && (req.AllowPrivate || req.Egress == "private") {
		return nil, errStatus(403, "a request from another host can't let machines reach this host's loopback and private addresses (the daemon allows it with --remote-allow-private)")
	}
	var site string
	var err error
	switch {
	case snap != nil && req.Site == snap.Site:
		// The snapshot's own site, the daemon's to name
		site = snap.Site
	case req.remote && !remote.IsURL(req.Site):
		if err := s.o.Remote.Path(req.Site, s.uploads()); err != nil {
			return nil, err
		}
		site, err = resolveSite(req.Site, false)
	default:
		site, err = resolveSite(req.Site, req.remote && !s.o.Remote.Private)
	}
	if err != nil {
		return nil, errStatus(400, "%v", err)
	}
	if snap != nil && site != snap.Site {
		return nil, errStatus(400, "snapshot %s is of %s, not %s", snap.Name, snap.Site, site)
	}
	name := req.Name
	if name == "" {
		name = strings.Map(func(r rune) rune {
			if r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
				return r
			}
			return '-'
		}, filepath.Base(site))
	}
	if err := validName(name); err != nil {
		return nil, errStatus(400, "%v", err)
	}
	maxMachines := req.MaxMachines
	if maxMachines <= 0 {
		maxMachines = 256
	}
	switch req.Egress {
	case "", "none", "internet", "private":
	default:
		return nil, errStatus(400, "egress %q: none, internet or private", req.Egress)
	}
	if req.Idle != 0 && req.Idle < Duration(time.Second) {
		return nil, errStatus(400, "idle %s: 0 (never), or a second or more", time.Duration(req.Idle))
	}
	if len(req.Warm) > 0 && snap != nil {
		return nil, errStatus(400, "warm: only a site's own template warms up (a snapshot is one team's machine, and the JIT profile it would teach is the site's, shared by every template of it)")
	}
	if req.WarmRuns < 0 || req.WarmRuns > maxWarmRuns {
		return nil, errStatus(400, "warm_runs %d: 1 to %d", req.WarmRuns, maxWarmRuns)
	}
	if req.Health != nil {
		h := copyHealth(req.Health)
		if err := checkHealth(h); err != nil {
			return nil, err
		}
		req.Health = h
	}
	for i, c := range req.Start {
		if strings.TrimSpace(c.Cmd) == "" {
			return nil, errStatus(400, "start: command %d is empty", i+1)
		}
		if c.Timeout < 0 {
			return nil, errStatus(400, "start: command %d: its timeout is 0 (the default, %s) or more", i+1, DefaultStartTimeout)
		}
	}
	s.mu.Lock()
	_, taken := s.st.Templates[name]
	s.mu.Unlock()
	if taken {
		return nil, errStatus(409, "a template called %s exists", name)
	}

	dir := filepath.Join(s.o.Dir, "templates", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	t := &Template{
		Name: name, Site: site, JobsRoot: filepath.Join(dir, "jobs"), Log: filepath.Join(dir, "log"),
		MaxMachines: maxMachines, VM: s.o.VM, Idle: req.Idle, Labels: req.Labels, Started: time.Now(),
		AllowPrivate: req.AllowPrivate, Egress: req.Egress, Health: req.Health, Start: req.Start,
		RestartApp: req.RestartApp,
	}
	if snap != nil {
		t.Snapshot = snap.Name
		t.SizeBytes = fileBytes(snap.Path) + fileBytes(snap.Path+userState)
	} else {
		t.SizeBytes = dirBytes(site)
	}
	if len(req.Warm) > 0 {
		runs := req.WarmRuns
		if runs == 0 {
			runs = defaultWarmRuns
		}
		if err := s.warm(t, req.Warm, runs); err != nil {
			_ = os.RemoveAll(dir)
			return nil, err
		}
		t.Warm = req.Warm
	}
	if err := s.startServer(t); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, taken := s.st.Templates[name]; taken {
		killGroup(t.Pid, syscall.SIGKILL)
		_ = os.RemoveAll(t.SocketDir)
		return nil, errStatus(409, "a template called %s exists", name)
	}
	s.st.Templates[name] = t
	s.save()
	s.note("template.added", "template "+name, "%s", t.Ready)
	return t, nil
}

const (
	defaultWarmRuns = 3
	maxWarmRuns     = 50
	warmTimeout     = 10 * time.Minute
)

// warm runs each of cmds on t's site `runs` times, one after another, each a one-shot run of its
// own in an empty workspace with no network: the site's JIT profile (in the daemon's cache,
// which its template servers read and never write) learns what they compiled, and the server
// started next compiles it before it forks a job. These are the operator's commands, run for no
// team: the only runs a shared profile may learn from. Their output goes to the template's log.
func (s *Server) warm(t *Template, cmds []string, runs int) error {
	log, err := os.OpenFile(t.Log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()
	for i, c := range cmds {
		if strings.TrimSpace(c) == "" {
			return errStatus(400, "warm: command %d is empty", i+1)
		}
	}
	for _, c := range cmds {
		for n := 1; n <= runs; n++ {
			ws, err := os.MkdirTemp(filepath.Dir(t.Log), "warm-")
			if err != nil {
				return err
			}
			args := []string{"run", t.Site, "--workspace", ws, "--cmd", c, "--timeout", strconv.Itoa(int(warmTimeout.Seconds())), "--egress", "none"}
			if _, err := os.Stat(filepath.Join(t.Site, "system", "filesystem")); err != nil {
				args = append(args, "--blobs", filepath.Join(filepath.Dir(t.Site), "blobs"))
			}
			fmt.Fprintf(log, "snowglobe: warm-up %d/%d: %s\n", n, runs, c)
			cmd := exec.CommandContext(context.Background(), s.o.VM, args...)
			cmd.Stdout, cmd.Stderr = log, log
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			begun := time.Now()
			if err := lifeline.Pass(cmd); err != nil {
				_ = os.RemoveAll(ws)
				return err
			}
			err = runFor(cmd, warmTimeout+time.Minute)
			_ = os.RemoveAll(ws)
			if err != nil {
				return errStatus(422, "template %s: warm-up %q failed (%v): %s", t.Name, c, err, lastLines(t.Log, 3))
			}
			fmt.Fprintf(log, "snowglobe: warm-up %d/%d done in %s\n", n, runs, time.Since(begun).Round(time.Millisecond))
		}
	}
	return nil
}

// runFor runs cmd to its end, killing its process group past `limit`.
func runFor(cmd *exec.Cmd, limit time.Duration) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	timer := time.AfterFunc(limit, func() { killGroup(cmd.Process.Pid, syscall.SIGKILL) })
	defer timer.Stop()
	return cmd.Wait()
}

// startServer starts a template's fork server and waits for it to have restored: its socket in a
// new short directory, its log appended to.
func (s *Server) startServer(t *Template) error {
	sockDir, err := shortDir()
	if err != nil {
		return err
	}
	t.SocketDir, t.Server = sockDir, filepath.Join(sockDir, "_server.sock")
	args := []string{"run", t.Site, "--serve", t.Server, "--jobs-root", t.JobsRoot, "--max-machines", strconv.Itoa(t.MaxMachines)}
	if t.AllowPrivate {
		args = append(args, "--allow-private")
	}
	if t.Egress != "" {
		args = append(args, "--egress", t.Egress)
	}
	if t.Snapshot != "" {
		s.mu.Lock()
		snap, ok := s.st.Snapshots[t.Snapshot]
		s.mu.Unlock()
		if !ok {
			_ = os.RemoveAll(sockDir)
			return errStatus(409, "template %s: its snapshot %s is gone", t.Name, t.Snapshot)
		}
		args = append(args, "--state", snap.Path)
	}
	// A pooled site keeps its blobs in the directory next to it
	if _, err := os.Stat(filepath.Join(t.Site, "system", "filesystem")); err != nil {
		args = append(args, "--blobs", filepath.Join(filepath.Dir(t.Site), "blobs"))
	}
	log, err := os.OpenFile(t.Log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		_ = os.RemoveAll(sockDir)
		return err
	}
	defer func() { _ = log.Close() }()
	// Where this start's lines begin: the restore line is looked for after it
	from, _ := log.Seek(0, io.SeekEnd)
	cmd := exec.CommandContext(context.Background(), s.o.VM, args...)
	cmd.Stdout, cmd.Stderr = log, log
	// A process group (and session) of its own, with its machines: they go together when the
	// template is removed or the daemon stops, and a ctrl-c meant for the daemon doesn't reach
	// them before it has stopped them in order
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// And they end with the daemon, however it ends: a crash closes their lifeline
	if err := lifeline.Pass(cmd); err != nil {
		_ = os.RemoveAll(sockDir)
		return err
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		_ = os.RemoveAll(sockDir)
		return errStatus(503, "the daemon is stopping")
	}
	err = cmd.Start()
	if err == nil {
		s.groups[cmd.Process.Pid] = true
	}
	s.mu.Unlock()
	if err != nil {
		_ = os.RemoveAll(sockDir)
		return err
	}
	t.Pid = cmd.Process.Pid
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		s.mu.Lock()
		delete(s.groups, t.Pid)
		s.mu.Unlock()
		close(exited)
	}()
	for deadline := time.Now().Add(restoreTimeout); ; time.Sleep(50 * time.Millisecond) {
		if line := lineWithFrom(t.Log, from, "serving jobs"); line != "" {
			t.Ready = line
			return nil
		}
		select {
		case <-exited:
			_ = os.RemoveAll(sockDir)
			return fmt.Errorf("template %s stopped while restoring: %s", t.Name, lastLines(t.Log, 5))
		default:
		}
		if time.Now().After(deadline) {
			killGroup(t.Pid, syscall.SIGKILL)
			_ = os.RemoveAll(sockDir)
			return fmt.Errorf("template %s did not restore within %s: %s", t.Name, restoreTimeout, lastLines(t.Log, 5))
		}
	}
}

// RemoveTemplate removes a template's machines, then the template.
func (s *Server) RemoveTemplate(name string) error {
	s.mu.Lock()
	t, ok := s.st.Templates[name]
	var machines []string
	for n, m := range s.st.Machines {
		if m.Template == name {
			machines = append(machines, n)
		}
	}
	s.mu.Unlock()
	if !ok {
		return errStatus(404, "no template called %s", name)
	}
	s.mu.Lock()
	for _, svc := range s.st.Services {
		if svc.Template == name {
			s.mu.Unlock()
			return errStatus(409, "service %s runs on template %s: remove it first", svc.Name, name)
		}
	}
	s.mu.Unlock()
	for _, m := range machines {
		_ = s.RemoveMachine(m)
	}
	// The server's process group: the server and anything of it still running
	// (No pid: a server that never started, or is starting again. kill(-0) would be this
	// daemon's own process group)
	if !t.Asleep && t.Pid > 0 {
		killGroup(t.Pid, syscall.SIGTERM)
		if !gone(t.Pid, stopGrace) {
			killGroup(t.Pid, syscall.SIGKILL)
		}
	}
	_ = os.RemoveAll(t.SocketDir)
	_ = os.RemoveAll(filepath.Join(s.o.Dir, "templates", name)) //nolint:gosec // G703: name is a template in the state, so it passed validName when it was added
	s.mu.Lock()
	delete(s.st.Templates, name)
	s.sweepUploads()
	s.save()
	s.mu.Unlock()
	s.note("template.removed", "template "+name, "removed")
	s.dropLinks(KindTemplate, name)
	return nil
}

// Templates lists the templates, by name.
func (s *Server) Templates() []Template {
	return s.TemplatesLabelled(nil)
}

// TemplatesLabelled lists the templates that have every one of labels, by name.
func (s *Server) TemplatesLabelled(labels map[string]string) []Template {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Template, 0, len(s.st.Templates))
	for _, t := range s.st.Templates {
		if !hasLabels(t.Labels, labels) {
			continue
		}
		if t.SizeBytes == 0 {
			// A template from before this was kept
			if sn, ok := s.st.Snapshots[t.Snapshot]; ok && t.Snapshot != "" {
				t.SizeBytes = fileBytes(sn.Path) + fileBytes(sn.Path+userState)
			} else if t.Snapshot == "" {
				t.SizeBytes = dirBytes(t.Site)
			}
		}
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// TemplateJob runs one job on a fresh fork of a template, which ends with it. The fork is a
// machine as far as the memory budget goes, and keeps its template awake while it runs.
func (s *Server) TemplateJob(ctx context.Context, name string, req control.JobRequest) (*control.JobResult, error) {
	t, done, err := s.awake(name) //nolint:contextcheck // waking the template outlives this job: other machines and jobs share it
	if err != nil {
		return nil, err
	}
	defer done()
	admitted, err := s.admitJob(name)
	if err != nil {
		return nil, err
	}
	defer admitted()
	return s.runJob(ctx, t.Server, name, req)
}

func resolveSite(site string, public bool) (string, error) {
	var err error
	switch {
	case site == "":
		return "", errors.New("site: a built site's directory, tarball or URL")
	case remote.IsURL(site) && public:
		site, err = remote.FetchPublic(site)
	case remote.IsURL(site):
		site, err = remote.Fetch(site)
	case remote.IsTarball(site):
		site, err = remote.Unpack(site)
	default:
		site, err = filepath.Abs(site)
	}
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(site, "run.json")); err != nil {
		return "", fmt.Errorf("%s isn't a built snowglobe site (no run.json)", site)
	}
	return site, nil
}

// shortDir makes a private directory short enough for the sockets in it (a Unix socket's path
// must fit in about 100 bytes): under the temporary directory, else /tmp.
func shortDir() (string, error) {
	for _, base := range []string{os.TempDir(), "/tmp"} {
		// The longest socket in it: a 63-character machine name
		if len(filepath.Join(base, "sgt-0123456789", strings.Repeat("m", 63)+".sock")) > 103 {
			continue
		}
		if d, err := os.MkdirTemp(base, "sgt-"); err == nil {
			return d, nil
		}
	}
	return "", errors.New("no temporary directory short enough for the machines' sockets")
}

// --- machines

// Up is a request for a machine.
type Up struct {
	Template string            `json:"template"`
	Name     string            `json:"name,omitempty"`
	Ports    []string          `json:"ports,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
	// A snapshot to start from instead of the template's state (of the same site)
	Snapshot string `json:"snapshot,omitempty"`
	// How long it lives, whatever it does (0: until it is removed)
	TTL Duration `json:"ttl,omitempty"`
	// Its network, at most its template's: none, https (TCP 443 and DNS, public addresses
	// only), internet or private ("": its template's). Every job on it has this one
	Egress string `json:"egress,omitempty"`
	// A health check on it (else its template's): reported, healed by a hook, and restarted by its
	// supervisor if it has one
	Health *Health `json:"health,omitempty"`
	// Refused at once when it doesn't fit the memory budget, rather than waiting for room (the
	// scaler's starts: it tries again on its next round)
	noWait bool
	// From another host
	remote bool
}

// Up forks a machine from a template: it lasts until it is removed, with its ports forwarded.
func (s *Server) Up(req Up) (*Machine, error) {
	begun := time.Now()
	m, err := s.up(req)
	if err == nil {
		s.meter.up(time.Since(begun))
	}
	return m, err
}

// maxJobOutput is how much of a job's output, and of its out/ files, the daemon keeps: the rest
// is dropped as it is read, and the output says how much went
var maxJobOutput int64 = 16 << 20

// runJob runs a job on the control socket sock, counted in the metrics, until it ends or ctx is
// done (its caller gone).
// Jobs being answered now, across templates and machines: when the last of a burst ends, the
// memory its requests and answers took goes back to the system (idleMemory), rather than staying
// with the daemon at the burst's high-water mark (~120 MB after 500 jobs 50 at once) until the Go
// runtime gets round to it
var jobsInFlight atomic.Int64

// idleMemory hands freed heap back to the system once no job has been running for a moment (and
// not more than every so often): a burst's buffers are garbage by then.
var idleMemory = struct {
	mu    sync.Mutex
	timer *time.Timer
}{}

const idleMemoryAfter = 2 * time.Second

func jobEnded() {
	if jobsInFlight.Add(-1) != 0 {
		return
	}
	idleMemory.mu.Lock()
	defer idleMemory.mu.Unlock()
	if idleMemory.timer != nil {
		idleMemory.timer.Reset(idleMemoryAfter)
		return
	}
	idleMemory.timer = time.AfterFunc(idleMemoryAfter, func() {
		idleMemory.mu.Lock()
		idleMemory.timer = nil
		idleMemory.mu.Unlock()
		if jobsInFlight.Load() == 0 {
			debug.FreeOSMemory()
		}
	})
}

func (s *Server) runJob(ctx context.Context, sock, name string, req control.JobRequest) (*control.JobResult, error) {
	jobsInFlight.Add(1)
	defer jobEnded()
	begun := time.Now()
	r, err := control.JobLimited(ctx, sock, name, req, maxJobOutput)
	s.meter.job(time.Since(begun), err)
	if len(req.Labels) > 0 {
		// A job its caller labelled (who it is for): its end, with them
		s.ev.publish(Event{Time: time.Now(), Kind: "job.ended", Subject: "machine " + name, Message: jobEnd(r, err), Labels: req.Labels})
	}
	if err != nil {
		return nil, err
	}
	if r.OutputCut > 0 || r.OutCut > 0 {
		s.note("job.cut", "machine "+name, "kept the first %s of its output and of out/: %d and %d bytes more were dropped", mb(maxJobOutput), r.OutputCut, r.OutCut)
	}
	if r.OutputCut > 0 {
		r.Output = fmt.Appendf(r.Output, "\n[snowglobe: %d more bytes of output were cut; the daemon keeps the first %s]\n", r.OutputCut, mb(maxJobOutput))
	}
	return r, nil
}

func (s *Server) up(req Up) (*Machine, error) { //nolint:gocyclo // a machine's start, each step undoing what came before it on failure
	name := req.Name
	if name == "" {
		name = randomName(req.Template)
	}
	if err := validName(name); err != nil {
		return nil, errStatus(400, "%v", err)
	}
	var ports []Port
	for _, spec := range req.Ports {
		p, err := ParsePort(spec)
		if err != nil {
			return nil, errStatus(400, "%v", err)
		}
		ports = append(ports, p)
	}
	if req.TTL < 0 {
		return nil, errStatus(400, "ttl: 0 or more")
	}
	switch req.Egress {
	case "", "none", "https", "internet":
	case "private":
		if req.remote && !s.o.Remote.Private {
			return nil, errStatus(403, "a request from another host can't let a machine reach this host's loopback and private addresses (the daemon allows it with --remote-allow-private)")
		}
	default:
		return nil, errStatus(400, "egress %s: none, https, internet or private", req.Egress)
	}
	if req.Health != nil {
		h, err := machineHealth(req.Health)
		if err != nil {
			return nil, err
		}
		req.Health = h
	}
	s.mu.Lock()
	_, ok := s.st.Templates[req.Template]
	_, taken := s.st.Machines[name]
	// Another up of the same name, still starting
	taken = taken || s.starting[name]
	if ok && !taken {
		s.starting[name] = true
	}
	s.mu.Unlock()
	if !ok {
		return nil, errStatus(404, "no template called %s", req.Template)
	}
	if taken {
		return nil, errStatus(409, "a machine called %s exists", name)
	}
	defer func() {
		s.mu.Lock()
		delete(s.starting, name)
		s.mu.Unlock()
	}()
	// Asleep: started again first
	t, done, err := s.awake(req.Template)
	if err != nil {
		return nil, err
	}
	defer done()
	if len(ports) > 0 || (req.Egress != "" && req.Egress != "none") || (req.Health != nil && req.Health.HTTP != nil) {
		if err := needsNetwork(t); err != nil {
			return nil, err
		}
	}
	state := ""
	if req.Snapshot != "" {
		var err error
		if state, err = s.restorable(req.Snapshot, t); err != nil {
			return nil, err
		}
		defer os.Remove(state)
		defer os.Remove(state + userState)
	}
	// Room in the memory budget, held until it is up
	wait := s.o.Wait
	if req.noWait {
		wait = 0
	}
	release, err := s.admit(t.Name, wait)
	if err != nil {
		return nil, err
	}
	defer release()
	s.mu.Lock()
	closing := s.closing
	s.mu.Unlock()
	if closing {
		return nil, errStatus(503, "the daemon is stopping")
	}
	// A directory of its own under the jobs root, which is all of the root it may touch once it
	// has read its state: a machine can't read what another machine saves, or starts from
	dir := filepath.Join(t.JobsRoot, ".machines", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	spawned, err := control.SpawnWith(t.Server, name, control.SpawnOptions{State: state, Egress: req.Egress, Dir: dir})
	if err != nil {
		_ = os.RemoveAll(dir)
		if strings.HasPrefix(err.Error(), "egress ") || strings.HasPrefix(err.Error(), "spawn: egress ") {
			return nil, errStatus(400, "%v", err)
		}
		return nil, errStatus(409, "%v", err)
	}
	m := &Machine{
		Name: name, Template: t.Name, Pid: spawned.Pid, Socket: spawned.Socket, Ports: ports, Labels: req.Labels, Snapshot: req.Snapshot, Created: time.Now(),
		Egress: req.Egress, Dir: dir, Health: req.Health,
	}
	if req.TTL > 0 {
		expires := m.Created.Add(time.Duration(req.TTL))
		m.Expires = &expires
	}
	if !filepath.IsAbs(m.Socket) {
		m.Socket = filepath.Join(t.SocketDir, filepath.Base(m.Socket))
	}
	if err := s.forward(m); err != nil {
		stop(m)
		_ = os.RemoveAll(dir)
		return nil, errStatus(400, "%v", err)
	}
	s.mu.Lock()
	s.st.Machines[name] = m
	s.save()
	s.mu.Unlock()
	s.note("machine.up", "machine "+name, "up from %s (pid %d)", t.Name, m.Pid)
	s.linkUp(m)
	err = nil
	if t.RestartApp {
		begun := time.Now()
		if err = control.RestartApp(m.Socket); err == nil {
			s.note("machine.restarted_app", "machine "+name, "started its site's app again in %d ms", time.Since(begun).Milliseconds())
		}
	}
	if err == nil {
		err = s.startMachine(m, t.Start)
	}
	if err != nil {
		s.note("machine.start_failed", "machine "+name, "%v", err)
		if _, e := s.takeDown(name); e == nil {
			s.dropLinks(KindMachine, name)
		}
		return nil, errStatus(422, "%s: %v", name, err)
	}
	return m, nil
}

// startMachine runs its template's start commands in machine m, in order, each to success in
// its time.
func (s *Server) startMachine(m *Machine, cmds []StartCommand) error {
	if len(cmds) == 0 {
		return nil
	}
	begun := time.Now()
	for i, c := range cmds {
		limit := time.Duration(c.Timeout)
		if limit <= 0 {
			limit = DefaultStartTimeout
		}
		ctx, cancel := context.WithTimeout(context.Background(), limit+30*time.Second)
		r, err := s.runJob(ctx, m.Socket, m.Name, control.JobRequest{Cmd: c.Cmd, Timeout: limit.Seconds()})
		cancel()
		what := fmt.Sprintf("start command %d of %d (%s)", i+1, len(cmds), firstLine(c.Cmd))
		switch {
		case err != nil:
			return fmt.Errorf("%s: %w", what, err)
		case r.TimedOut || r.Status == nil:
			return fmt.Errorf("%s ran past its time (%s): %s", what, limit, outputTail(r.Output))
		case *r.Status != 0:
			return fmt.Errorf("%s exited %d: %s", what, *r.Status, outputTail(r.Output))
		}
	}
	s.note("machine.started", "machine "+m.Name, "ran its %d start command(s) in %d ms", len(cmds), time.Since(begun).Milliseconds())
	return nil
}

// outputTail is the end of what a command printed, for an error.
func outputTail(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > 5 {
		lines = lines[len(lines)-5:]
	}
	if s := strings.Join(lines, "\n"); s != "" {
		return s
	}
	return "(no output)"
}

// firstLine is a command by its first line, for an error.
func firstLine(cmd string) string {
	line, _, more := strings.Cut(strings.TrimSpace(cmd), "\n")
	if more {
		return line + " …"
	}
	return line
}

// RemoveMachine stops a machine and forgets it.
func (s *Server) RemoveMachine(name string) error {
	if _, err := s.takeDown(name); err != nil {
		s.forgetEnded(name)
		return err
	}
	s.note("machine.removed", "machine "+name, "removed")
	s.dropLinks(KindMachine, name)
	return nil
}

// takeDown stops a machine and forgets it, but not the links to and from it: a machine its
// supervisor restarts (as it was) keeps them. It is what the machine was.
func (s *Server) takeDown(name string) (*Machine, error) {
	s.mu.Lock()
	// Being taken down already: once it is, what has the name (nothing, or what was started again
	// under it) is what this is about
	for s.stopping[name] {
		s.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		s.mu.Lock()
	}
	m, ok := s.st.Machines[name]
	ls := s.forwards[name]
	delete(s.forwards, name)
	if ok {
		s.stopping[name] = true
	}
	s.mu.Unlock()
	if !ok {
		return nil, errStatus(404, "no machine called %s", name)
	}
	for _, l := range ls {
		_ = l.Close()
	}
	stop(m)
	if m.Dir != "" {
		_ = os.RemoveAll(m.Dir)
	}
	s.mu.Lock()
	delete(s.st.Machines, name)
	delete(s.stopping, name)
	s.save()
	s.mu.Unlock()
	s.used(m.Template)
	s.unlinkMachine(name)
	s.forget(name)
	s.sup.takeEnded(name)
	c := *m
	return &c, nil
}

// stop ends a machine: asked, then made to.
func stop(m *Machine) {
	_ = syscall.Kill(m.Pid, syscall.SIGTERM)
	for deadline := time.Now().Add(stopGrace); time.Now().Before(deadline) && control.Alive(m.Socket); {
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(m.Pid, syscall.SIGKILL)
	_ = os.Remove(m.Socket)
}

// Machines lists the machines with every label in labels, by name.
func (s *Server) Machines(labels map[string]string) []Machine {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Machine{}
	for _, m := range s.st.Machines {
		if hasLabels(m.Labels, labels) {
			out = append(out, *m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Machine is the machine called name.
func (s *Server) Machine(name string) (*Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.st.Machines[name]
	if !ok {
		return nil, errStatus(404, "no machine called %s", name)
	}
	c := *m
	return &c, nil
}

// Job runs a job on a machine's serial shell.
func (s *Server) Job(ctx context.Context, name string, req control.JobRequest) (*control.JobResult, error) {
	m, err := s.Machine(name)
	if err != nil {
		return nil, err
	}
	// A service's replica is busy while the job runs; one being stopped takes none
	if m.Labels[serviceLabel] != "" {
		if !s.claim(name) {
			return nil, errStatus(409, "replica %s is stopping (send the job to its service)", name)
		}
		defer s.touch(name, -1)
	}
	return s.runJob(ctx, m.Socket, name, req)
}

// forward listens on a machine's host ports (filling in those the system picks) and connects each
// connection to its guest port through the machine's control socket.
func (s *Server) forward(m *Machine) error {
	var ls []net.Listener
	for i, p := range m.Ports {
		l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", net.JoinHostPort(p.IP, strconv.Itoa(p.Host)))
		if err != nil {
			for _, l := range ls {
				_ = l.Close()
			}
			return fmt.Errorf("port %s: %w", p, err)
		}
		m.Ports[i].Host = l.Addr().(*net.TCPAddr).Port
		ls = append(ls, l)
		go accept(l, func(c net.Conn) { splice(c, m.Socket, p.Guest) })
	}
	s.mu.Lock()
	s.forwards[m.Name] = ls
	s.mu.Unlock()
	return nil
}

// accept hands each connection to l to serve, until l is closed. One that can't be taken (the
// daemon is out of descriptors, say) is not the listener's end: the next is waited for.
func accept(l net.Listener, serve func(net.Conn)) {
	for {
		c, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go serve(c)
	}
}

// splice connects a host connection to a guest port, each way until it ends.
func splice(c net.Conn, sock string, guest int) {
	defer func() { _ = c.Close() }()
	g, err := control.Connect(sock, guest)
	if err != nil {
		return
	}
	defer func() { _ = g.Close() }()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(g, c)
		control.CloseWrite(g)
		close(done)
	}()
	_, _ = io.Copy(c, g)
	control.CloseWrite(c) // (TCP from a host port, a Unix socket from a link)
	<-done
}

// reap forgets machines that stopped and templates whose server did (with their machines). A
// template a service runs on is kept, asleep: the service's next replica starts its server again.
func (s *Server) reap(ctx context.Context) { //nolint:gocognit // one sweep under the lock over dead machines, templates and what hangs off them
	t := time.NewTicker(s.reapEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var deadMachines, deadTemplates []string
		templates := s.Templates()
		for j := range templates {
			tm := &templates[j]
			if !tm.Asleep && !alive(tm.Pid) {
				deadTemplates = append(deadTemplates, tm.Name)
			}
		}
		machineList := s.Machines(nil)
		for j := range machineList {
			m := &machineList[j]
			if !control.Alive(m.Socket) { //nolint:contextcheck // a sweep once started is finished, even as the daemon stops
				deadMachines = append(deadMachines, m.Name)
			}
		}
		if len(deadMachines)+len(deadTemplates) == 0 {
			continue
		}
		s.mu.Lock()
		// Stopping: what it stops is not to be forgotten as dead
		if s.closing {
			s.mu.Unlock()
			return
		}
		// What each was: its supervisor (if any) starts it again as it was
		gone := map[string]Machine{}
		for _, n := range deadMachines {
			m, ok := s.st.Machines[n]
			if !ok || s.stopping[n] || control.Alive(m.Socket) { //nolint:contextcheck // a sweep once started is finished, even as the daemon stops
				continue
			}
			gone[n] = *m
			for _, l := range s.forwards[n] {
				_ = l.Close()
			}
			delete(s.forwards, n)
			delete(s.st.Machines, n)
			_ = syscall.Kill(m.Pid, syscall.SIGKILL)
			_ = os.Remove(m.Socket)
			s.note("machine.stopped", "machine "+n, "stopped (its process is gone)")
		}
		for _, n := range deadTemplates {
			t, ok := s.st.Templates[n]
			if !ok || t.Asleep || alive(t.Pid) {
				continue
			}
			for mn, m := range s.st.Machines {
				if m.Template != n {
					continue
				}
				gone[mn] = *m
				for _, l := range s.forwards[mn] {
					_ = l.Close()
				}
				delete(s.forwards, mn)
				delete(s.st.Machines, mn)
				_ = syscall.Kill(m.Pid, syscall.SIGKILL)
				// Its link sockets and links go below, as a dead machine's do
				deadMachines = append(deadMachines, mn)
			}
			killGroup(t.Pid, syscall.SIGKILL)
			_ = os.RemoveAll(t.SocketDir)
			var used []string
			for _, svc := range s.st.Services {
				if svc.Template == n {
					used = append(used, svc.Name)
				}
			}
			if len(used) > 0 {
				sort.Strings(used)
				t.Asleep, t.Pid, t.Server, t.SocketDir, t.Ready = true, 0, "", "", ""
				s.note("template.stopped", "template "+n, "its server stopped, and its machines with it; started again on the next use of service %s", strings.Join(used, ", "))
				continue
			}
			delete(s.st.Templates, n)
			s.note("template.stopped", "template "+n, "its server stopped, and its machines with it")
		}
		s.save()
		s.mu.Unlock()
		for _, n := range deadMachines {
			if s.hasLocked(KindMachine, n) {
				continue
			}
			s.unlinkMachine(n)
			s.forget(n)
			if m, ok := gone[n]; ok && s.ended(m) { //nolint:contextcheck // a sweep once started is finished, even as the daemon stops
				// Its supervisor starts it again: its links stay
				continue
			}
			s.dropLinks(KindMachine, n) //nolint:contextcheck // a sweep once started is finished, even as the daemon stops
		}
		for _, n := range deadTemplates {
			if !s.hasLocked(KindTemplate, n) {
				s.dropLinks(KindTemplate, n) //nolint:contextcheck // a sweep once started is finished, even as the daemon stops
			}
		}
	}
}

// hasLocked is has, taking s.mu.
func (s *Server) hasLocked(kind, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.has(kind, name)
}

// --- snapshots

// Snapshot saves a running machine whole as name: the machine writes it under its template's
// jobs root (all its sandbox lets it write), and the daemon keeps it with its own.
func (s *Server) Snapshot(machine, name string) (*Snapshot, error) {
	return s.SnapshotWith(machine, name, nil)
}

// SnapshotWith is Snapshot, with labels.
func (s *Server) SnapshotWith(machine, name string, labels map[string]string) (*Snapshot, error) {
	m, err := s.Machine(machine)
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = randomName(machine)
	}
	if err := validName(name); err != nil {
		return nil, errStatus(400, "%v", err)
	}
	s.mu.Lock()
	t, ok := s.st.Templates[m.Template]
	_, taken := s.st.Snapshots[name]
	// Another save of the same name, still being written
	taken = taken || s.snapshotting[name]
	if ok && !taken {
		s.snapshotting[name] = true
	}
	s.mu.Unlock()
	if !ok {
		return nil, errStatus(404, "%s: its template %s is gone", machine, m.Template)
	}
	if taken {
		return nil, errStatus(409, "a snapshot called %s exists", name)
	}
	defer func() {
		s.mu.Lock()
		delete(s.snapshotting, name)
		s.mu.Unlock()
	}()
	// Written where the machine may write: its own directory (a machine from before it had one:
	// the jobs root's)
	staging := m.Dir
	if staging == "" {
		staging = filepath.Join(t.JobsRoot, ".snapshots")
	}
	kept := filepath.Join(s.o.Dir, "snapshots")
	for _, d := range []string{staging, kept} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	written := filepath.Join(staging, name+".zst")
	saved, err := control.Save(m.Socket, written)
	if err != nil {
		_ = os.Remove(written) //nolint:gosec // G703: name passed validName above, and the rest are the daemon's own directories
		return nil, err
	}
	snap := &Snapshot{
		Name: name, Site: t.Site, Template: t.Name, Machine: machine, Path: filepath.Join(kept, name+".zst"),
		Bytes: saved.Bytes, Ms: saved.Ms, Labels: labels, Created: time.Now(),
	}
	if err := os.Rename(written, snap.Path); err != nil { //nolint:gosec // G703: name passed validName above, and the rest are the daemon's own directories
		_ = os.Remove(written)             //nolint:gosec // G703: name passed validName above, and the rest are the daemon's own directories
		_ = os.Remove(written + userState) //nolint:gosec // G703: name passed validName above, and the rest are the daemon's own directories
		return nil, err
	}
	// A machine with no kernel: its program's process, saved beside it
	if _, err := os.Stat(written + userState); err == nil { //nolint:gosec // G703: name passed validName above, and the rest are the daemon's own directories
		if err := os.Rename(written+userState, snap.Path+userState); err != nil { //nolint:gosec // G703: name passed validName above, and the rest are the daemon's own directories
			_ = os.Remove(snap.Path) //nolint:gosec // G703: name passed validName above, and the rest are the daemon's own directories
			return nil, err
		}
	}
	snap.SizeBytes = fileBytes(snap.Path) + fileBytes(snap.Path+userState)
	s.mu.Lock()
	s.st.Snapshots[name] = snap
	s.save()
	s.mu.Unlock()
	s.note("snapshot.saved", "snapshot "+name, "of %s, %d bytes in %d ms", machine, saved.Bytes, saved.Ms)
	return snap, nil
}

// Snapshots lists the snapshots, by name.
func (s *Server) Snapshots() []Snapshot {
	return s.SnapshotsLabelled(nil)
}

// SnapshotsLabelled lists the snapshots that have every one of labels, by name.
func (s *Server) SnapshotsLabelled(labels map[string]string) []Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Snapshot, 0, len(s.st.Snapshots))
	for _, sn := range s.st.Snapshots {
		if !hasLabels(sn.Labels, labels) {
			continue
		}
		c := *sn
		// What it holds now (a snapshot from before this was kept, too)
		c.SizeBytes = fileBytes(c.Path) + fileBytes(c.Path+userState)
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// RemoveSnapshot deletes a snapshot.
func (s *Server) RemoveSnapshot(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sn, ok := s.st.Snapshots[name]
	if !ok {
		return errStatus(404, "no snapshot called %s", name)
	}
	for _, t := range s.st.Templates {
		if t.Snapshot == name {
			return errStatus(409, "template %s is made of snapshot %s: remove it first", t.Name, name)
		}
	}
	_ = os.Remove(sn.Path)
	_ = os.Remove(sn.Path + userState)
	delete(s.st.Snapshots, name)
	s.sweepUploads()
	s.save()
	s.ev.publish(Event{Time: time.Now(), Kind: "snapshot.removed", Subject: "snapshot " + name, Message: "removed"})
	return nil
}

// userState is the suffix of what a snapshot of a machine with no kernel keeps beside its machine:
// its program's process (snowglobe-vm writes both)
const userState = ".user"

// restorable puts snapshot name where template t's machines may read it (its jobs root: their
// sandbox reads nothing else of the daemon's), as a link, and returns that path for the spawn.
func (s *Server) restorable(name string, t *Template) (string, error) {
	s.mu.Lock()
	sn, ok := s.st.Snapshots[name]
	s.mu.Unlock()
	if !ok {
		return "", errStatus(404, "no snapshot called %s", name)
	}
	if sn.Site != t.Site {
		return "", errStatus(400, "snapshot %s is of %s, and template %s of %s", name, sn.Site, t.Name, t.Site)
	}
	dir := filepath.Join(t.JobsRoot, ".restore")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	link := filepath.Join(dir, randomName(name)+".zst")
	if err := os.Link(sn.Path, link); err != nil {
		return "", err
	}
	if _, err := os.Stat(sn.Path + userState); err == nil {
		if err := os.Link(sn.Path+userState, link+userState); err != nil {
			_ = os.Remove(link)
			return "", err
		}
	}
	return link, nil
}

// --- HTTP

// Handler is the API. Each group of routes is on or off by the daemon's Features, here and only
// here: one that is off keeps its routes, answered with a 404 that names the mode (replyOff).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	f := s.o.Features
	if f.Mode == "" {
		f = modes["full"]
	}
	groups := []struct {
		on    bool
		route func(Router)
	}{
		{true, s.coreRoutes},
		{f.Events, func(r Router) { r.HandleFunc("GET /v1/events", s.serveEvents) }},
		{f.Metrics, func(r Router) {
			r.HandleFunc("GET /v1/metrics", s.serveMetrics)
			r.HandleFunc("GET /metrics", s.servePrometheus)
		}},
		{f.Builds, s.buildRoutes},
		{f.Builds, s.contextRoutes},
		{f.Ports, s.portRoutes},
		{f.Machines, s.runRoutes},
		{f.Links, s.linkRoutes},
		{f.Links, s.graphRoutes},
		{f.Fleets, func(r Router) {
			if s.o.Routes != nil {
				s.o.Routes(r)
			}
		}},
		{f.Templates, s.templateRoutes},
		{f.Machines, s.machineRoutes},
		{f.Jobs, s.jobRoutes},
		{f.Snapshots, s.snapshotRoutes},
		{f.Services, s.serviceRoutes},
		{f.Machines, s.supervisorRoutes},
	}
	for _, g := range groups {
		if g.on {
			g.route(mux)
		} else {
			g.route(off{mux, f})
		}
	}
	return mux
}

// coreRoutes are in every mode: whether it answers, which it is, what it holds, and its stop.
func (s *Server) coreRoutes(mux Router) {
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"ok": true}, nil)
	})
	mux.HandleFunc("GET /v1/version", func(w http.ResponseWriter, r *http.Request) {
		reply(w, Version{Version: s.o.Version, Mode: s.o.Features.Mode, Features: s.o.Features}, nil)
	})
	// Stop the daemon, and everything it started; answered once that has stopped
	mux.HandleFunc("POST /v1/shutdown", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		quit := s.quit
		s.mu.Unlock()
		if quit == nil {
			reply(w, nil, errStatus(409, "not serving"))
			return
		}
		quit()
		<-s.stopped
		reply(w, map[string]any{"stopped": true}, nil)
	})
	mux.HandleFunc("GET /v1/stats", func(w http.ResponseWriter, r *http.Request) {
		reply(w, s.Stats(), nil)
	})
}

func (s *Server) templateRoutes(mux Router) {
	mux.HandleFunc("POST /v1/sites", s.serveUpload)
	mux.HandleFunc("GET /v1/templates", func(w http.ResponseWriter, r *http.Request) {
		reply(w, s.TemplatesLabelled(labelQuery(r)), nil)
	})
	mux.HandleFunc("POST /v1/templates", func(w http.ResponseWriter, r *http.Request) {
		var req AddTemplate
		if err := decode(r, &req); err != nil {
			reply(w, nil, err)
			return
		}
		req.remote = IsRemote(r)
		v, err := s.AddTemplate(req) //nolint:contextcheck // what this starts or stops is the daemon's, not the request's: a client going away must not cut it short
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/templates/{name}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"removed": r.PathValue("name")}, s.RemoveTemplate(r.PathValue("name"))) //nolint:contextcheck // what this starts or stops is the daemon's, not the request's: a client going away must not cut it short
	})
	mux.HandleFunc("PUT /v1/templates/{name}/health", s.serveSetHealth(KindTemplate))
}

func (s *Server) machineRoutes(mux Router) {
	mux.HandleFunc("GET /v1/machines/{name}/attach", s.serveAttach)
	mux.HandleFunc("GET /v1/machines", func(w http.ResponseWriter, r *http.Request) {
		reply(w, s.withChecks(s.Machines(labelQuery(r))), nil)
	})
	mux.HandleFunc("POST /v1/machines", func(w http.ResponseWriter, r *http.Request) {
		var req Up
		if err := decode(r, &req); err != nil {
			reply(w, nil, err)
			return
		}
		req.remote = IsRemote(r)
		v, err := s.Up(req) //nolint:contextcheck // what this starts or stops is the daemon's, not the request's: a client going away must not cut it short
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/machines/{name}", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.Machine(r.PathValue("name"))
		if err == nil {
			v = &s.withChecks([]Machine{*v})[0]
		}
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/machines/{name}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"removed": r.PathValue("name")}, s.RemoveMachine(r.PathValue("name"))) //nolint:contextcheck // what this starts or stops is the daemon's, not the request's: a client going away must not cut it short
	})
	mux.HandleFunc("PUT /v1/machines/{name}/health", s.serveSetHealth(KindMachine))
}

// SetHealthRequest changes a health check in place (Health nil: none), adding Labels.
type SetHealthRequest struct {
	Health *Health           `json:"health"`
	Labels map[string]string `json:"labels,omitempty"`
}

func (s *Server) serveSetHealth(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req SetHealthRequest
		if err := decode(r, &req); err != nil {
			reply(w, nil, err)
			return
		}
		err := s.SetHealth(kind, r.PathValue("name"), req.Health, req.Labels)
		reply(w, map[string]any{"kind": kind, "name": r.PathValue("name"), "health": req.Health != nil}, err)
	}
}

// withChecks fills in how each machine's health checks are going.
func (s *Server) withChecks(ms []Machine) []Machine {
	s.svc.mu.Lock()
	defer s.svc.mu.Unlock()
	for i := range ms {
		if h := s.svc.health[ms[i].Name]; h != nil {
			rh := h.ReplicaHealth
			ms[i].Checks = &rh
		}
	}
	return ms
}

func (s *Server) supervisorRoutes(mux Router) {
	mux.HandleFunc("GET /v1/supervisors", func(w http.ResponseWriter, r *http.Request) {
		reply(w, s.Supervisors(), nil)
	})
	mux.HandleFunc("POST /v1/supervisors", func(w http.ResponseWriter, r *http.Request) {
		var req Supervisor
		if err := decode(r, &req); err != nil {
			reply(w, nil, err)
			return
		}
		v, err := s.AddSupervisor(req)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/supervisors/{name}", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.SupervisorStatus(r.PathValue("name"))
		reply(w, v, err)
	})
	mux.HandleFunc("PUT /v1/supervisors/{name}", func(w http.ResponseWriter, r *http.Request) {
		var req Supervisor
		if err := decode(r, &req); err != nil {
			reply(w, nil, err)
			return
		}
		v, err := s.UpdateSupervisor(r.PathValue("name"), req) //nolint:contextcheck // what this starts or stops is the daemon's, not the request's: a client going away must not cut it short
		reply(w, v, err)
	})
	mux.HandleFunc("POST /v1/supervisors/{name}/restart", func(w http.ResponseWriter, r *http.Request) {
		if err := s.RestartSupervisor(r.PathValue("name")); err != nil { //nolint:contextcheck // what this starts or stops is the daemon's, not the request's: a client going away must not cut it short
			reply(w, nil, err)
			return
		}
		v, err := s.SupervisorStatus(r.PathValue("name"))
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/supervisors/{name}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"removed": r.PathValue("name")}, s.RemoveSupervisor(r.PathValue("name"))) //nolint:contextcheck // what this starts or stops is the daemon's, not the request's: a client going away must not cut it short
	})
}

func (s *Server) jobRoutes(mux Router) {
	mux.HandleFunc("POST /v1/templates/{name}/jobs", func(w http.ResponseWriter, r *http.Request) {
		var req control.JobRequest
		if err := decode(r, &req); err != nil {
			reply(w, nil, err)
			return
		}
		v, err := s.TemplateJob(r.Context(), r.PathValue("name"), req)
		replyJob(w, v, err)
	})
	mux.HandleFunc("POST /v1/machines/{name}/jobs", func(w http.ResponseWriter, r *http.Request) {
		var req control.JobRequest
		if err := decode(r, &req); err != nil {
			reply(w, nil, err)
			return
		}
		v, err := s.Job(r.Context(), r.PathValue("name"), req)
		replyJob(w, v, err)
	})
	mux.HandleFunc("POST /v1/services/{name}/jobs", func(w http.ResponseWriter, r *http.Request) {
		var req control.JobRequest
		if err := decode(r, &req); err != nil {
			reply(w, nil, err)
			return
		}
		v, err := s.ServiceJob(r.Context(), r.PathValue("name"), req)
		replyJob(w, v, err)
	})
}

func (s *Server) snapshotRoutes(mux Router) {
	mux.HandleFunc("POST /v1/machines/{name}/snapshots", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name   string            `json:"name"`
			Labels map[string]string `json:"labels"`
		}
		if err := decode(r, &req); err != nil {
			reply(w, nil, err)
			return
		}
		v, err := s.SnapshotWith(r.PathValue("name"), req.Name, req.Labels) //nolint:contextcheck // what this starts or stops is the daemon's, not the request's: a client going away must not cut it short
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/snapshots", func(w http.ResponseWriter, r *http.Request) {
		reply(w, s.SnapshotsLabelled(labelQuery(r)), nil)
	})
	mux.HandleFunc("DELETE /v1/snapshots/{name}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"removed": r.PathValue("name")}, s.RemoveSnapshot(r.PathValue("name")))
	})
}

func (s *Server) serviceRoutes(mux Router) {
	mux.HandleFunc("GET /v1/services", func(w http.ResponseWriter, r *http.Request) {
		reply(w, s.Services(), nil)
	})
	mux.HandleFunc("POST /v1/services", func(w http.ResponseWriter, r *http.Request) {
		var req Service
		if err := decode(r, &req); err != nil {
			reply(w, nil, err)
			return
		}
		v, err := s.AddService(req) //nolint:contextcheck // what this starts or stops is the daemon's, not the request's: a client going away must not cut it short
		reply(w, v, err)
	})
	mux.HandleFunc("GET /v1/services/{name}", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.ServiceStatus(r.PathValue("name"))
		reply(w, v, err)
	})
	mux.HandleFunc("PUT /v1/services/{name}/health", s.serveSetHealth(KindService))
	mux.HandleFunc("POST /v1/services/{name}/heal", func(w http.ResponseWriter, r *http.Request) {
		if err := s.HealService(r.PathValue("name")); err != nil {
			reply(w, nil, err)
			return
		}
		v, err := s.ServiceStatus(r.PathValue("name"))
		reply(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/services/{name}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"removed": r.PathValue("name")}, s.RemoveService(r.PathValue("name"))) //nolint:contextcheck // what this starts or stops is the daemon's, not the request's: a client going away must not cut it short
	})
}

// maxBody bounds a request: a job's files ride in it
const maxBody = 256 << 20

func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(v); err != nil {
		return errStatus(400, "request: %v", err)
	}
	// Read to its end: only then does the server watch the connection, and end the request's
	// context when its client goes (a job is cancelled when its caller disconnects)
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxBody))
	return nil
}

// replyJob answers a job: one its machine couldn't run (a limit it can't enforce, say) is the
// job's failure, answered 200 with a JobResult whose error says why; anything else as reply.
func replyJob(w http.ResponseWriter, v *control.JobResult, err error) {
	if je, ok := errors.AsType[*control.JobError](err); ok {
		reply(w, &control.JobResult{Error: je.Msg}, nil)
		return
	}
	reply(w, v, err)
}

// labelQuery is a request's ?label=k=v (any number of them: all must match).
func labelQuery(r *http.Request) map[string]string {
	labels := map[string]string{}
	for _, l := range r.URL.Query()["label"] {
		k, v, _ := strings.Cut(l, "=")
		labels[k] = v
	}
	return labels
}

// hasLabels says whether have has every one of want.
func hasLabels(have, want map[string]string) bool {
	for k, v := range want {
		if got, ok := have[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// fileBytes is what a file holds on disk (0 if there is none).
func fileBytes(path string) int64 {
	fi, err := os.Stat(path) //nolint:gosec // G703: only ever given paths the daemon keeps in its state
	if err != nil {
		return 0
	}
	return fi.Size()
}

// dirBytes is what the regular files under dir hold, not following links.
func dirBytes(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(statusOf(err))
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(v)
}

// withToken lets through only requests that bear the token.
func (s *Server) withToken(h http.Handler) http.Handler {
	want := []byte("Bearer " + s.o.Token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			reply(w, nil, errStatus(401, "a token is needed (Authorization: Bearer ...)"))
			return
		}
		h.ServeHTTP(w, markRemote(r))
	})
}

// --- small helpers

// killGroup signals process group pid, if pid names one: kill(-0) or kill(-(-1)) would reach
// this daemon's own group, or every process it may signal.
func killGroup(pid int, sig syscall.Signal) {
	if pid > 1 {
		_ = syscall.Kill(-pid, sig)
	}
}

// loopback says whether a listen address is reachable from this host only.
func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func gone(pid int, d time.Duration) bool {
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if !alive(pid) {
			return true
		}
	}
	return !alive(pid)
}

func lineWithFrom(path string, from int64, s string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	_, _ = f.Seek(from, io.SeekStart)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.Contains(sc.Text(), s) {
			return sc.Text()
		}
	}
	return ""
}

func lastLines(path string, n int) string {
	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// needsNetwork refuses ports on a template whose site was built without a network: its guest has
// no network device, so there is nothing a forwarded connection could reach (as `run -p` says).
func needsNetwork(t *Template) error {
	var run struct {
		Network string `json:"network"`
	}
	data, err := os.ReadFile(filepath.Join(t.Site, "run.json"))
	if err != nil {
		return err
	}
	if json.Unmarshal(data, &run) != nil || run.Network != "fetch" {
		return errStatus(400, "ports need a guest with a network: template %s's site was built without one (build it with --network fetch)", t.Name)
	}
	return nil
}
