# snowglobe orchestration

Goal: snowglobe as one self-contained tool that packages (`build`), runs (`run`) and orchestrates
(`daemon`, `service` and `apply`) Linux machines, with no Docker, KVM or root at run time:
Firecracker plus a small control plane, on Linux and macOS alike, with sites that also run in a
browser. Measured against Firecracker in `bench/machines/README.md`.

## Built

| PR | What |
|---|---|
| #37 | `run --fork`: an instance whose every `sh` runs on a fresh fork of one restore |
| #38 | The fork server compiles the site's JIT profile once, before forking (armless 0.7.0) |
| #39 | Persistent forks: a fork server's `spawn` makes a lasting machine; `connect` on control sockets |
| #40 | `snowglobe daemon`, `template`, `up`, and the HTTP/JSON API |
| #41 | Snapshots of running machines: `snapshot save`, `up --snapshot`, `template add --snapshot` |
| #42 | Services: replicas on demand behind ports the daemon holds, scale to zero |
| #44 | Ports only on templates whose guest has a network |
| #45 | Memory budget with a queue, machine TTL, templates that sleep when idle |
| #46 | Events (`/v1/events`, `snowglobe events`), `/v1/stats` and `snowglobe top` |
| #47 | Fleets: `snowglobe apply`, `diff` and `down` with a `snowglobe.toml` |
| #48 | Native runs share their snapshot's memory: an image mapped copy-on-write (armless 0.8.0) |

### The primitive: machines forked from one restore

A template is a site restored once by a fork server (`snowglobe-vm run SITE --serve SOCK
--jobs-root DIR`), whose JIT has compiled the site's profile before any fork. Its socket takes:

- `{"mode": "job", ...}`: one job on a fresh fork, which ends with it.
- `{"mode": "spawn", "name": N, "state": PATH?}`: a fork that lasts as a machine, serving its own
  control socket `N.sock` beside the server's; from a saved state under the jobs root when given.
  Machines count against `--max-machines`, apart from jobs' `--max-jobs`.

A machine's control socket (also any `run --detached` instance's) takes `exec`, `attach`, `job`,
`save` (the whole machine, zstd, to a path its sandbox may write) and `connect` (the socket becomes
a connection to a guest port). A fork's sandbox (Landlock and seccomp, or Seatbelt) binds no TCP
port of its own, so whoever holds the host's port forwards it in through `connect`.

A fork shares the template's memory copy-on-write: ~20 ms and ~15 MB a machine on Linux.

### The daemon

One process per host (`snowglobe daemon`) keeps templates, machines, snapshots and services in
`state.json` under the user cache (`$SNOWGLOBE_DAEMON_DIR`), and serves the API on a 0600 Unix
socket there, and over TCP to requests bearing a token (`--listen ADDR --token-file F`). Template
servers run in sessions of their own (a process group with their machines), and nothing the
daemon starts outlives it. Stopped (SIGINT, SIGTERM, `snowglobe daemon stop`, `POST
/v1/shutdown`), it saves the replicas of services that keep their state, interrupts its builds,
and stops every server's and build's process group: SIGTERM, up to 5 s (a second interrupt skips the wait), then SIGKILL; their
sockets go and `state.json` says nothing runs. Killed outright (a crash, `kill -9`, the OOM
killer), it can't: each `snowglobe-vm` it starts inherits a lifeline, the read end of a pipe whose
only write end the daemon holds (`SNOWGLOBE_LIFELINE` names it), and stops when it reads
end-of-file; a fork server makes one of its own for its machines and jobs, so they end with it;
a build's `snowglobe build` passes one on to its `snowglobe-vm snapshot`. Started again, a daemon
takes nothing back: it starts its templates again from their sites (those asleep stay asleep),
holds its services' ports and starts their replicas (to their minimum), and forgets machines.

```
GET    /v1/health
POST   /v1/shutdown                  stop it and what it started (answered once they have)
GET    /v1/templates                 POST /v1/templates {site, name?, max_machines?, snapshot?}
DELETE /v1/templates/{t}             (its machines too; refused while a service runs on it)
POST   /v1/templates/{t}/jobs        a job on a fresh fork
GET    /v1/machines?label=k=v        POST /v1/machines {template, name?, ports?, labels?, snapshot?}
GET    /v1/machines/{m}              DELETE /v1/machines/{m}
POST   /v1/machines/{m}/jobs         {cmd, env?, files?, timeout?} → {status, output, out, ...}
POST   /v1/machines/{m}/snapshots    {name?} → snapshot
GET    /v1/snapshots                 DELETE /v1/snapshots/{s}
GET    /v1/services                  POST /v1/services {name, template, ports?, min, max, idle,
                                                        concurrency, state, labels?}
GET    /v1/services/{s}              DELETE /v1/services/{s}
POST   /v1/services/{s}/heal         start healing over (no longer degraded, no backoff)
POST   /v1/services/{s}/jobs         a job on one of its replicas (started if at zero)
PUT    /v1/{services,machines,templates}/{n}/health   {health | null, labels?}: changed in place
GET    /v1/supervisors               POST /v1/supervisors {name, strategy, children, max_restarts,
                                                           max_seconds, labels?}
GET    /v1/supervisors/{s}           PUT (in place) · DELETE · POST /v1/supervisors/{s}/restart
```

The CLI reaches it automatically: `sh`, `cp`, `mcp`, `exec`, `attach`, `ps` and `stop` find the
daemon's machines (and `sh` its services) when there is no instance of that name;
`SNOWGLOBE_DAEMON=http://HOST:PORT` with `SNOWGLOBE_DAEMON_TOKEN` points it at another daemon.

### Snapshots

A snapshot is the whole machine: memory, running processes, and the files its guest wrote (armless
saves the 9p filesystem's written contents). The machine writes it under its template's jobs root
(all its sandbox writes) and the daemon moves it into its own `snapshots/`; a machine started from
it reads it through a link placed in its template's jobs root. A snapshot goes only onto templates
of its own site. A template of a snapshot (`--state FILE` to the fork server) serves that state
in place of the site's: set a machine up once, then fork it already set up.

### Services and scale to zero

A service holds host ports; each connection (or job) goes to the least busy replica under
`--concurrency`, else a new one up to `--max`, else the least busy. Replicas with no connection or
job for `--idle` stop, down to `--min`; with `--min 0` the next request forks one again (~20 ms
to an answer when the template is a snapshot with its server listening). `--state keep` (one
replica) saves the replica before it stops and starts the next one from that save; `discard`
starts each from the template. A host port
another program has as the daemon starts again is tried until it is free (1 s apart, up to 30 s).

A health check (`[services.N.health]`) catches replicas that are running but broken: the reaper
already drops a machine whose process died. It is an HTTP GET to a guest port whose status must be
in a range (a port that only accepts connections doesn't pass, so TCP isn't offered), or a command
in the guest that must exit 0. Checks go straight to the machine (`control.Connect`,
`control.JobLimited`) rather than through `pickReplica`/`runJob`, so they don't count as use, don't
add to job metrics and don't keep a template awake. Nothing is checked at zero, and replicas being
stopped or within one interval of their idle deadline are left alone. After `failures` in a row (once
`grace` is over), a replica is unhealthy and `heal` applies: `replace` takes it out of service
(skipped by `pickReplica`, not counted towards `max` or `min`), lets connections drain and stops it;
`drain` keeps it out of service until idle; `hook` runs `heal_cmd` and checks it again, then
replaces it; `none` only reports. `pickReplica` puts an unhealthy replica last whatever the strategy
(still in service until healed): below `max` and not degraded, a new replica starts rather than use
one; at `max`, or degraded, it is used rather than refuse the connection. A replacement starts at once only below `min`; above it, the next
use starts one, so healing never keeps a service from zero. An unhealthy replica is never saved
(`state keep` would carry a broken state on); after a second heal in a row the next replica starts
from the template. Heals of one service are serial with exponential backoff from `interval` (capped
at 5 minutes), so a shared dependency's outage doesn't replace every replica at once; after 5 in a
row with no replica passing, the service is `degraded` and healing stops until one passes or
`HealService` (`service heal`, `heal_service`) drops its heal record and its replicas' hook marks.
`wait_ready` holds a new replica's first connection until it passes (up to `grace`); it is off by
default because it adds a check to every start from zero.

Machines (not replicas) are checked the same way (`machineHealthLocked`): their own `Health`, else
their template's, keyed `machine:NAME` in `heals` (a name has no colon). A machine heals by `none`
(its default) or `hook`: replacing a machine loses what it wrote, so only a supervisor restarts one.
A template's `Health` is what its services and machines without their own take
(`serviceHealthLocked`). `SetHealth` changes any of the three in place and drops the affected
records, so checks start over; the fleet leaves health out of a spec's hash and plans a change to it
as an `update` step (`*`) that calls it, also relabelling a service hashed with its check by 0.23 or
0.24 (`Object.Legacy`).

### Supervisors

`supervisor.go`. A supervisor is an ordered list of children (services, machines, supervisors),
each `permanent`, `transient` or `temporary`, a strategy (`one_for_one`, `one_for_all`,
`rest_for_one`) and an intensity (`max_restarts` within `max_seconds`, 3 in 60s). A child is of at
most one supervisor, and supervisors don't go round in a circle. A child fails when `runProbe`
moves it (or a service's replica) to unhealthy, or when `reap` finds its process gone (`ended`);
the supervised child's own heal is skipped in `probe`. `childFailed` drops what restart types say
is a normal exit (temporary always; transient when its process ended) and hands the rest to
`supervise`, one restart at a time per supervisor: it checks the child still failed (another
restart may have come first), counts the restart, and restarts what the strategy says, stopped in
reverse order then started in order (`restartChildren`). A machine is taken down without dropping
its links (`takeDown`) and upped again as it was (`upAgain`); a service loses the failed replica
(its own failure) or all its running replicas (a sibling's) and is topped up to as many as ran; a
supervisor restarts its children and its count. Over its intensity a supervisor fails itself: a
nested one is its parent's failed child (`failEscalated`), a top-level one is `degraded` until
`RestartSupervisor`. `stopping` keeps `reap` off a machine being stopped on purpose, which would
otherwise read as a crash and restart it twice.

### Limits and lifecycle

- **Memory budget** (`daemon --memory`, none by default): template servers' and machines' memory
  (Linux: each process's PSS; macOS: RSS, which counts shared pages in full) plus a new machine's
  estimate (the median of its template's machines, else 64 MB) must fit. Admissions go one at a
  time, each held until its machine is up; one that doesn't fit waits up to `--wait` (30 s), then
  is refused with a 429 saying what is used, the budget, and the estimate.
- **Time to live** (`up --ttl`): the machine is stopped when it is up, whatever it is doing.
- **Templates that sleep** (`template add --idle`, off by default): with no machine and no job for
  that long, the server stops (asleep in `template ls`); the next `up`, job or replica restores it
  first (~1.4 s for the curl example, prewarm included). A snapshot a template is made of can't be
  removed under it.

### Events and top

Everything the daemon does is an event (`Kind`, `Subject`, `Message`, a sequence number): the last
200 are kept, and `/v1/events` streams them as server-sent events, those kept after `?after=SEQ`
first; a listener that doesn't keep up misses events rather than holding the daemon up.
`/v1/stats` counts templates (awake), machines, services and snapshots, and measures memory by
template server and machine against the budget. `snowglobe events` prints the stream and
`snowglobe top` redraws the daemon every second from both.

### Fleets

`snowglobe apply` reads a `snowglobe.toml` (`internal/fleet`): templates (`site`, `build` of a
Dockerfile directory into `.snowglobe/<fleet>/<template>` beside the file, or `snapshot`),
snapshots (a machine of a template, `run` commands that must succeed, a `ready` command retried
until it does, then saved), services and machines (`count` of them). Everything it makes carries
`snowglobe.fleet` (the fleet's name) and `snowglobe.spec` (a hash of its entry and of what it is
made from), so a plan is: create what is missing, replace what has another hash (a rebuilt base
changes the hashes of everything made from it), remove what carries the fleet's label and is no
longer in the file, and refuse names that are someone else's. Removals go first, what is made
from something before it; creations follow in dependency order. `diff` prints the plan; `down`
removes everything with the fleet's label.

## Not built yet

1. Several hosts (a daemon per host, one scheduling), per-machine networks, metrics.
2. A smaller snowglobe-vm heap: with the snapshot's memory shared, most of what an instance takes
   is the runtime's own (~40 MB live and ~36 MB freed but not given back, on macOS).
3. Commands over a guest agent (vsock) instead of the serial shell, and the JIT's next steps
   (blocks chained across pages, guest registers kept in host registers).

## Decisions

- API on a Unix socket and over TCP with a bearer token (`--listen` refuses to start without one).
- The CLI goes through the daemon by itself when one runs; standalone instances work as before.
- Snapshots are whole machine states (zstd), not deltas over the template: simple, and 10–20 MB
  for the python example.
- Scale to zero applies to services (not to plain machines or template servers yet); its state is
  per service, `discard` or `keep`.
