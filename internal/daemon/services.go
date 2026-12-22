package daemon

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/filipecabaco/snowglobe/internal/control"
)

// A service is a template's machines behind host ports the daemon holds: each connection goes to
// one of its replicas, started on demand. With Min 0 it scales to zero: replicas idle for Idle
// are stopped, and the next connection (or job) starts one again in tens of milliseconds. State
// "keep" saves the replica before it stops and starts the next one from that save; "discard"
// starts every replica from the template.

// Service is a service's configuration and what it keeps between replicas.
type Service struct {
	Name     string `json:"name"`
	Template string `json:"template"`
	Ports    []Port `json:"ports,omitempty"`
	// Replicas kept running (0: scale to zero), and the most it starts
	Min int `json:"min"`
	Max int `json:"max"`
	// How long a replica may have no connection or job before it is stopped (above Min)
	Idle Duration `json:"idle"`
	// Connections a replica takes before another is started (up to Max)
	Concurrency int `json:"concurrency"`
	// "discard": a replica starts from the template; "keep": from the last one's save
	State string `json:"state"`
	// How its replicas are checked, and what is done with one that fails (none: not checked)
	Health *Health `json:"health,omitempty"`
	// The snapshot the next replica starts from (State "keep")
	Saved   string            `json:"saved,omitempty"`
	Labels  map[string]string `json:"labels,omitempty"`
	Created time.Time         `json:"created"`
}

// ServiceStatus is a service with its replicas as they are now.
type ServiceStatus struct {
	Service
	Replicas []Replica `json:"replicas"`
	// Its replicas' health, summed up (with a health check): starting, healthy, unhealthy, idle
	// (none running) or degraded (healing given up)
	ServiceHealth string `json:"service_health,omitempty"`
	// Its template's health check, when it has none of its own (what its replicas are checked by)
	InheritedHealth *Health `json:"inherited_health,omitempty"`
	// The supervisor it is a child of, if any
	Supervisor string `json:"supervisor,omitempty"`
}

// Replica is a service's machine, with what it is doing.
type Replica struct {
	Machine string    `json:"machine"`
	Active  int       `json:"active"`
	Last    time.Time `json:"last"`
	// How its checks go (its service has a health check)
	Health *ReplicaHealth `json:"health,omitempty"`
}

// Duration is a time.Duration as JSON: "5m", "30s" (or nanoseconds).
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) {
	return []byte(`"` + time.Duration(d).String() + `"`), nil
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		v, err := time.ParseDuration(string(b[1 : len(b)-1]))
		*d = Duration(v)
		return err
	}
	var n int64
	_, err := fmt.Sscan(string(b), &n)
	*d = Duration(n)
	return err
}

// serviceLabel marks a service's replicas
const serviceLabel = "snowglobe.service"

// activity is what a replica is doing: connections open, and when it last did anything; and
// whether it is being stopped, when nothing more goes to it.
type activity struct {
	active   int
	last     time.Time
	stopping bool
}

// services is the daemon's running side of its services: listeners, and its replicas' activity.
type services struct {
	mu        sync.Mutex
	listeners map[string][]net.Listener
	activity  map[string]*activity
	// One start at a time per service, so that a burst of connections to a service at zero
	// starts one replica, not one each
	starting map[string]*sync.Mutex
	// Replicas' health checks, by machine, and services' heals, by service
	health map[string]*replicaHealth
	heals  map[string]*serviceHeal
}

func newServices() *services {
	return &services{
		listeners: map[string][]net.Listener{}, activity: map[string]*activity{}, starting: map[string]*sync.Mutex{},
		health: map[string]*replicaHealth{}, heals: map[string]*serviceHeal{},
	}
}

// touch records that machine did something (a connection opened (+1) or closed (-1), a job (0)).
func (s *Server) touch(machine string, delta int) {
	s.svc.mu.Lock()
	defer s.svc.mu.Unlock()
	a := s.svc.activity[machine]
	if a == nil {
		if delta < 0 {
			return // forgotten meanwhile: there is nothing to count its end from
		}
		a = &activity{}
		s.svc.activity[machine] = a
	}
	// (Not below 0: it may be another machine's by now, of the same name)
	a.active = max(a.active+delta, 0)
	a.last = time.Now()
}

// claim counts a connection or job on replica machine, unless it is being stopped.
func (s *Server) claim(machine string) bool {
	s.svc.mu.Lock()
	defer s.svc.mu.Unlock()
	a := s.svc.activity[machine]
	if a == nil {
		a = &activity{}
		s.svc.activity[machine] = a
	}
	if a.stopping {
		return false
	}
	a.active++
	a.last = time.Now()
	return true
}

// markStopping marks a replica as being stopped, so that nothing more goes to it: only while it
// has been idle for idle (unless force), and once. With mark false it only says whether it would.
func (s *Server) markStopping(machine string, idle time.Duration, force, mark bool) bool {
	s.svc.mu.Lock()
	defer s.svc.mu.Unlock()
	a := s.svc.activity[machine]
	if a == nil {
		a = &activity{last: time.Now()}
		s.svc.activity[machine] = a
		if !force {
			// Not seen doing anything yet: idle from now
			return false
		}
	}
	if a.stopping || !force && (a.active > 0 || time.Since(a.last) < idle) {
		return false
	}
	a.stopping = a.stopping || mark
	return true
}

// AddService validates a service, holds its ports and starts its Min replicas.
func (s *Server) AddService(req Service) (*ServiceStatus, error) {
	if err := validName(req.Name); err != nil {
		return nil, errStatus(400, "%v", err)
	}
	if req.Min < 0 {
		return nil, errStatus(400, "min: 0 or more")
	}
	if req.Max == 0 {
		req.Max = max(req.Min, 1)
	}
	if req.Max < max(req.Min, 1) {
		return nil, errStatus(400, "max %d: at least min (%d) and 1", req.Max, req.Min)
	}
	if req.Concurrency <= 0 {
		req.Concurrency = 10
	}
	if req.Idle == 0 {
		req.Idle = Duration(5 * time.Minute)
	}
	if req.Idle < Duration(time.Second) {
		return nil, errStatus(400, "idle %s: a second or more", time.Duration(req.Idle))
	}
	switch req.State {
	case "":
		req.State = "discard"
	case "discard":
	case "keep":
		// One machine's state, carried from replica to replica
		if req.Max != 1 {
			return nil, errStatus(400, "state keep: one replica at most (max 1), whose state the next one carries on")
		}
	default:
		return nil, errStatus(400, "state %q: discard or keep", req.State)
	}
	if req.Health != nil {
		h := *req.Health
		if h.HTTP != nil {
			c := *h.HTTP
			h.HTTP = &c
		}
		if err := checkHealth(&h); err != nil {
			return nil, err
		}
		req.Health = &h
	}
	s.mu.Lock()
	_, taken := s.st.Services[req.Name]
	t, ok := s.st.Templates[req.Template]
	s.mu.Unlock()
	if taken {
		return nil, errStatus(409, "a service called %s exists", req.Name)
	}
	if !ok {
		return nil, errStatus(404, "no template called %s", req.Template)
	}
	if len(req.Ports) > 0 || req.Health != nil && req.Health.HTTP != nil {
		if err := needsNetwork(t); err != nil {
			return nil, err
		}
	}
	svc := req
	svc.Saved = ""
	svc.Created = time.Now()
	svc.Ports = append([]Port(nil), req.Ports...)
	for i := range svc.Ports {
		// No address: this host's loopback, as up's ports (never every interface by omission)
		if svc.Ports[i].IP == "" {
			svc.Ports[i].IP = "127.0.0.1"
		}
	}
	if err := s.listenService(&svc); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if _, taken := s.st.Services[svc.Name]; taken {
		s.mu.Unlock()
		s.closeListeners(svc.Name)
		return nil, errStatus(409, "a service called %s exists", svc.Name)
	}
	s.st.Services[svc.Name] = &svc
	s.save()
	s.mu.Unlock()
	if err := s.topUp(svc.Name, svc.Min, false); err != nil {
		_ = s.RemoveService(svc.Name)
		return nil, err
	}
	s.note("service.added", "service "+svc.Name, "on %s, %d to %d replicas of %s, idle %s, state %s%s", portList(svc.Ports), svc.Min, svc.Max,
		svc.Template, time.Duration(svc.Idle), svc.State, svc.Health.describe())
	return s.ServiceStatus(svc.Name)
}

func portList(ps []Port) string {
	if len(ps) == 0 {
		return "no ports"
	}
	out := ""
	var outSb262 strings.Builder
	for i, p := range ps {
		if i > 0 {
			outSb262.WriteString(", ")
		}
		outSb262.WriteString(p.String())
	}
	out += outSb262.String()
	return out
}

// listenService holds a service's host ports (filling in those the system picks). The name is
// held first, so that two services of one name never both listen.
func (s *Server) listenService(svc *Service) error {
	s.svc.mu.Lock()
	if _, held := s.svc.listeners[svc.Name]; held {
		s.svc.mu.Unlock()
		return errStatus(409, "a service called %s exists", svc.Name)
	}
	s.svc.listeners[svc.Name] = nil
	s.svc.mu.Unlock()
	ls, err := openPorts(svc)
	s.svc.mu.Lock()
	if err != nil {
		delete(s.svc.listeners, svc.Name)
	} else {
		s.svc.listeners[svc.Name] = ls
	}
	s.svc.mu.Unlock()
	if err != nil {
		return err
	}
	s.acceptOn(svc, ls)
	return nil
}

// openPorts listens on a service's host ports (filling in those the system picks): all of them, or
// none.
func openPorts(svc *Service) ([]net.Listener, error) {
	var ls []net.Listener
	for i, p := range svc.Ports {
		l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", net.JoinHostPort(p.IP, strconv.Itoa(p.Host)))
		if err != nil {
			for _, l := range ls {
				_ = l.Close()
			}
			return nil, errStatus(400, "port %s: %v", p, err)
		}
		svc.Ports[i].Host = l.Addr().(*net.TCPAddr).Port
		ls = append(ls, l)
	}
	return ls, nil
}

// acceptOn serves a service's host ports, as openPorts opened them.
func (s *Server) acceptOn(svc *Service, ls []net.Listener) {
	for i, l := range ls {
		go s.acceptService(svc.Name, l, svc.Ports[i].Guest)
	}
}

// relistenAfter is how soon a service's busy port is tried again, twice as long each time up to
// relistenMost. (A variable so that tests needn't wait it out.)
var relistenAfter = time.Second

const relistenMost = 30 * time.Second

// relisten holds the ports of a service that couldn't have them as the daemon started (another
// program had one: an earlier daemon still going, say), trying until it does, the service is
// removed or ctx is done.
func (s *Server) relisten(ctx context.Context, name string) {
	s.mu.Lock()
	svc := s.st.Services[name]
	s.mu.Unlock()
	if svc == nil {
		return
	}
	for wait := relistenAfter; ; wait = min(2*wait, relistenMost) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		// Not one removed since, nor another added by its name
		s.mu.Lock()
		ours := s.st.Services[name] == svc
		mine := *svc
		mine.Ports = slices.Clone(svc.Ports)
		s.mu.Unlock()
		if !ours {
			return
		}
		ls, err := openPorts(&mine) //nolint:contextcheck // only the bind, at once
		if err != nil {
			continue
		}
		// Taken with the service still there and the daemon not stopping: who removes it, or stops,
		// then closes them
		s.mu.Lock()
		s.svc.mu.Lock()
		if s.st.Services[name] != svc || s.closing || ctx.Err() != nil {
			s.svc.mu.Unlock()
			s.mu.Unlock()
			for _, l := range ls {
				_ = l.Close()
			}
			return
		}
		s.svc.listeners[name] = ls
		s.svc.mu.Unlock()
		s.mu.Unlock()
		s.acceptOn(&mine, ls) //nolint:contextcheck // what a connection starts is the daemon's, stopped by stopAll, not by ctx
		s.note("service.listening", "service "+name, "on %s, busy until now", portList(mine.Ports))
		return
	}
}

// closeListeners lets go of a service's host ports.
func (s *Server) closeListeners(name string) {
	s.svc.mu.Lock()
	defer s.svc.mu.Unlock()
	for _, l := range s.svc.listeners[name] {
		_ = l.Close()
	}
	delete(s.svc.listeners, name)
}

func (s *Server) acceptService(name string, l net.Listener, guest int) {
	accept(l, func(c net.Conn) {
		m, err := s.pickReplica(name)
		if err != nil {
			s.note("service.error", "service "+name, "%v", err)
			_ = c.Close()
			return
		}
		defer s.touch(m.Name, -1)
		splice(c, m.Socket, guest)
	})
}

// replicas are a service's machines, by name.
func (s *Server) replicas(name string) []Machine {
	return s.Machines(map[string]string{serviceLabel: name})
}

// pickReplica is the replica a connection or job goes to: the least busy one under the service's
// concurrency, else a new one (up to Max), else the least busy. A service at zero starts one.
// The replica is claimed for it (counted busy) as it is picked, so that the scaler can't stop it
// in between: the caller ends it with touch(m.Name, -1). Replicas being stopped aren't picked.
func (s *Server) pickReplica(name string) (*Machine, error) {
	s.mu.Lock()
	svc, ok := s.st.Services[name]
	var conc, maxN int
	var health *Health
	if ok {
		conc, maxN, health = svc.Concurrency, svc.Max, s.serviceHealthLocked(svc)
	}
	s.mu.Unlock()
	if !ok {
		return nil, errStatus(404, "no service called %s", name)
	}
	pick := func() (*Machine, bool) {
		all := s.replicas(name)
		s.svc.mu.Lock()
		defer s.svc.mu.Unlock()
		// Neither one being stopped nor one out of service (it doesn't count towards Max either)
		var rs []Machine
		for j := range all {
			m := &all[j]
			if a := s.svc.activity[m.Name]; (a == nil || !a.stopping) && !s.outLocked(m.Name) {
				rs = append(rs, *m)
			}
		}
		if len(rs) == 0 {
			return nil, false
		}
		busy := func(m Machine) int {
			if a := s.svc.activity[m.Name]; a != nil {
				return a.active
			}
			return 0
		}
		// One that failed its check (and isn't healed yet) goes last: one that works, even a busy
		// one, comes first
		sick := func(m Machine) bool {
			h := s.svc.health[m.Name]
			return h != nil && h.State == Unhealthy
		}
		sort.SliceStable(rs, func(i, j int) bool {
			if si, sj := sick(rs[i]), sick(rs[j]); si != sj {
				return sj
			}
			return busy(rs[i]) < busy(rs[j])
		})
		least := rs[0]
		// Room for another: when the best is full, or every one is unhealthy (unless the service
		// gave up healing: another would fail too, so what there is is used)
		st := s.svc.heals[name]
		more := busy(least) >= conc || sick(least) && (st == nil || !st.degraded)
		if more && len(rs) < maxN {
			return nil, false
		}
		a := s.svc.activity[least.Name]
		if a == nil {
			a = &activity{}
			s.svc.activity[least.Name] = a
		}
		a.active++
		a.last = time.Now()
		return &least, true
	}
	if m, ok := pick(); ok {
		s.waitReady(health, m.Name)
		return m, nil
	}
	// Room for another: one start at a time, then look again (another may have started it)
	lock := s.startLock(name)
	lock.Lock()
	m, ok := pick()
	if !ok {
		var err error
		if m, err = s.startReplica(name, false); err != nil {
			lock.Unlock()
			return nil, err
		}
		s.touch(m.Name, 1)
	}
	lock.Unlock()
	// (Claimed: the scaler leaves it be while it is waited for)
	s.waitReady(health, m.Name)
	return m, nil
}

// startLock is a service's lock for starting replicas: every start (for a connection, for its
// minimum, when it is added) holds it and counts the replicas again under it, so that a replica
// still starting (not yet listed) is never started twice.
func (s *Server) startLock(name string) *sync.Mutex {
	s.svc.mu.Lock()
	defer s.svc.mu.Unlock()
	lock := s.svc.starting[name]
	if lock == nil {
		lock = &sync.Mutex{}
		s.svc.starting[name] = lock
	}
	return lock
}

// topUp starts replicas of a service until it has want in service, counting them under its start
// lock. noWait: a start that doesn't fit the memory budget is refused at once (the scaler's).
func (s *Server) topUp(name string, want int, noWait bool) error {
	lock := s.startLock(name)
	lock.Lock()
	defer lock.Unlock()
	in, _ := s.inService(s.replicas(name))
	for running := len(in); running < want; running++ {
		if _, err := s.startReplica(name, noWait); err != nil {
			return err
		}
	}
	return nil
}

// startReplica starts one of a service's replicas: from its last save (state keep), else from
// its template. Its start lock is held.
func (s *Server) startReplica(name string, noWait bool) (*Machine, error) {
	s.mu.Lock()
	svc, ok := s.st.Services[name]
	var req Up
	var cur Service
	if ok {
		cur = *svc
		req = Up{Template: svc.Template, Name: randomName(name), Labels: map[string]string{serviceLabel: name}, noWait: noWait}
		// A replica is of its service's fleet and instance: its instance's links are its own
		for _, k := range []string{"snowglobe.fleet", InstanceLabel} {
			if v := svc.Labels[k]; v != "" {
				req.Labels[k] = v
			}
		}
		if svc.State == "keep" {
			req.Snapshot = svc.Saved
		}
	}
	s.mu.Unlock()
	if !ok {
		return nil, errStatus(404, "no service called %s", name)
	}
	fresh := req.Snapshot != "" && s.startsFresh(name)
	if fresh {
		// Its last save failed its check as well: from the template this time
		req.Snapshot = ""
	}
	begun := time.Now()
	m, err := s.Up(req)
	if err != nil {
		return nil, fmt.Errorf("service %s: a replica: %w", name, err)
	}
	s.touch(m.Name, 0)
	s.watch(cur, *m)
	from := "its template"
	switch {
	case req.Snapshot != "":
		from = "its last state"
	case fresh:
		from = "its template (its last state failed its health check)"
	}
	s.note("service.replica_up", "service "+name, "replica %s up from %s in %d ms", m.Name, from, time.Since(begun).Milliseconds())
	return m, nil
}

// ServiceJob runs a job on one of a service's replicas (starting one if it is at zero).
func (s *Server) ServiceJob(ctx context.Context, name string, req control.JobRequest) (*control.JobResult, error) {
	m, err := s.pickReplica(name) //nolint:contextcheck // a replica started for this job stays up for the service when the job is done
	if err != nil {
		return nil, err
	}
	defer s.touch(m.Name, -1)
	return s.runJob(ctx, m.Socket, m.Name, req)
}

// scale stops what has been idle too long, above each service's Min (saving it first, state
// keep), and starts what is missing below it.
func (s *Server) scale() {
	s.mu.Lock()
	var svcs []Service
	for _, svc := range s.st.Services {
		svcs = append(svcs, *svc)
	}
	s.mu.Unlock()
	for i := range svcs {
		svc := &svcs[i]
		rs, out := s.inService(s.replicas(svc.Name))
		// Out of service (drained): stopped once idle, whatever the minimum (it isn't counted)
		for j := range out {
			m := &out[j]
			s.stopReplica(*svc, *m, false)
		}
		running := len(rs)
		for j := range rs {
			m := &rs[j]
			if running <= svc.Min {
				break
			}
			if s.stopReplica(*svc, *m, false) {
				running--
			}
		}
		if running < svc.Min {
			// Not waiting for room in the memory budget: tried again on the next round
			if err := s.topUp(svc.Name, svc.Min, true); err != nil {
				s.o.Logf("%v", err)
			}
		}
	}
}

// stopReplica stops a replica once it is idle (or at once, force), and says whether it did: saved
// first when its service keeps state. Marked as stopping first, nothing more goes to it; with
// state kept, its service's start lock is held until it is gone, so that the next replica starts
// from this save and not the last.
func (s *Server) stopReplica(svc Service, m Machine, force bool) bool {
	idle := time.Duration(svc.Idle)
	// Busy: not waiting for the lock to find that out
	if !force && !s.markStopping(m.Name, idle, false, false) {
		return false
	}
	if svc.State == "keep" {
		lock := s.startLock(svc.Name)
		lock.Lock()
		defer lock.Unlock()
	}
	if _, err := s.Machine(m.Name); err != nil {
		// Gone meanwhile (stopped by another)
		return false
	}
	if !s.markStopping(m.Name, idle, force, true) {
		return false
	}
	// One that failed its health check is not saved: the next starts from the last good save
	unsaved := s.unsaved(m.Name)
	if svc.State == "keep" && !unsaved {
		snap, err := s.Snapshot(m.Name, randomName(svc.Name+"-state"))
		if err != nil {
			// Not stopped: its state would be lost
			s.note("service.error", "service "+svc.Name, "saving %s before it stops: %v", m.Name, err)
			s.svc.mu.Lock()
			if a := s.svc.activity[m.Name]; a != nil {
				a.stopping = false
			}
			s.svc.mu.Unlock()
			return false
		}
		s.mu.Lock()
		old, kept := "", false
		if cur, ok := s.st.Services[svc.Name]; ok {
			old, cur.Saved, kept = cur.Saved, snap.Name, true
			s.save()
		}
		s.mu.Unlock()
		if !kept {
			// The service was removed meanwhile: nothing will start from it
			old = snap.Name
		}
		if old != "" {
			_ = s.RemoveSnapshot(old)
		}
	}
	_ = s.RemoveMachine(m.Name)
	s.forget(m.Name)
	if unsaved {
		s.note("service.replica_stopped", "service "+svc.Name, "replica %s stopped, unsaved: it failed its health check", m.Name)
	} else {
		s.note("service.replica_stopped", "service "+svc.Name, "replica %s stopped, idle %s", m.Name, time.Duration(svc.Idle))
	}
	return true
}

// scaleEvery is how often idle replicas are looked for
var scaleEvery = time.Second

func (s *Server) scaler(ctx context.Context) {
	t := time.NewTicker(s.scaleEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.scale()     //nolint:contextcheck // a round once started is finished; ctx ending stops the loop between rounds
			s.probe()     //nolint:contextcheck // a round once started is finished; ctx ending stops the loop between rounds
			s.lifecycle() //nolint:contextcheck // a round once started is finished; ctx ending stops the loop between rounds
		}
	}
}

// RemoveService stops a service's replicas, lets go of its ports and drops its saved state. It
// is forgotten first, so that nothing starts another replica of it, and its start lock waited
// for, so that a replica still starting is up (and then stopped) before its replicas are listed.
func (s *Server) RemoveService(name string) error {
	s.mu.Lock()
	svc, ok := s.st.Services[name]
	if ok {
		delete(s.st.Services, name)
		s.save()
	}
	s.mu.Unlock()
	if !ok {
		return errStatus(404, "no service called %s", name)
	}
	s.closeListeners(name)
	lock := s.startLock(name)
	lock.Lock()
	replicas := s.replicas(name)
	for i := range replicas {
		m := &replicas[i]
		_ = s.RemoveMachine(m.Name)
		s.forget(m.Name)
	}
	s.svc.mu.Lock()
	delete(s.svc.starting, name)
	delete(s.svc.heals, name)
	s.svc.mu.Unlock()
	lock.Unlock()
	// (Read once its replicas are gone: a save before a stop updated it until it was forgotten)
	s.mu.Lock()
	saved := svc.Saved
	s.mu.Unlock()
	if saved != "" {
		_ = s.RemoveSnapshot(saved)
	}
	s.note("service.removed", "service "+name, "removed")
	s.dropLinks(KindService, name)
	return nil
}

// ServiceStatus is a service and its replicas now.
func (s *Server) ServiceStatus(name string) (*ServiceStatus, error) {
	s.mu.Lock()
	svc, ok := s.st.Services[name]
	var st ServiceStatus
	var health *Health
	if ok {
		st.Service = *svc
		health = s.serviceHealthLocked(svc)
		if svc.Health == nil && health != nil {
			st.InheritedHealth = health
		}
		if sup := s.supervisorOfLocked(KindService, name); sup != nil {
			st.Supervisor = sup.Name
		}
	}
	s.mu.Unlock()
	if !ok {
		return nil, errStatus(404, "no service called %s", name)
	}
	st.Replicas = []Replica{}
	replicas := s.replicas(name)
	for i := range replicas {
		m := &replicas[i]
		r := Replica{Machine: m.Name}
		s.svc.mu.Lock()
		if a := s.svc.activity[m.Name]; a != nil {
			r.Active, r.Last = a.active, a.last
		}
		if h := s.svc.health[m.Name]; h != nil && health != nil {
			rh := h.ReplicaHealth
			r.Health = &rh
		}
		s.svc.mu.Unlock()
		st.Replicas = append(st.Replicas, r)
	}
	if health != nil {
		s.svc.mu.Lock()
		h := s.svc.heals[name]
		degraded := h != nil && h.degraded
		s.svc.mu.Unlock()
		st.ServiceHealth = serviceHealth(st.Replicas, degraded)
	}
	return &st, nil
}

// Services lists the services and their replicas, by name.
func (s *Server) Services() []ServiceStatus {
	s.mu.Lock()
	var names []string
	for n := range s.st.Services {
		names = append(names, n)
	}
	s.mu.Unlock()
	sort.Strings(names)
	out := []ServiceStatus{}
	for _, n := range names {
		if st, err := s.ServiceStatus(n); err == nil {
			out = append(out, *st)
		}
	}
	return out
}
