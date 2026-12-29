// snowglobe packages a Docker image into a static website that runs it in the browser: the
// image boots on Linux inside armless, a 64-bit ARM machine compiled to WebAssembly, is
// snapshotted once its app is ready, and visitors restore that snapshot in about a second.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/filipecabaco/snowglobe/internal/boot"
	"github.com/filipecabaco/snowglobe/internal/build"
	"github.com/filipecabaco/snowglobe/internal/bundle"
	"github.com/filipecabaco/snowglobe/internal/instance"
	"github.com/filipecabaco/snowglobe/internal/learn"
	"github.com/filipecabaco/snowglobe/internal/lifeline"
	"github.com/filipecabaco/snowglobe/internal/mcp"
	"github.com/filipecabaco/snowglobe/internal/native"
	"github.com/filipecabaco/snowglobe/internal/pack"
	"github.com/filipecabaco/snowglobe/internal/pool"
	"github.com/filipecabaco/snowglobe/internal/pwa"
	"github.com/filipecabaco/snowglobe/internal/remote"
	"github.com/filipecabaco/snowglobe/internal/serve"
	"github.com/filipecabaco/snowglobe/internal/site"
	"github.com/filipecabaco/snowglobe/internal/tools"
)

// Set at release time with -ldflags "-X main.version=..."; `go install ...@v1.2.3` can't pass
// ldflags, so main falls back to the module version Go records in the binary
var version string

func moduleVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

const usage = `snowglobe runs a Docker image where Docker isn't: in a browser tab, from one binary, or as an agent's sandbox.

Usage:
  snowglobe build <dockerfile dir | image> [flags]   build the site
  snowglobe serve [dir] [--port 8000]                preview a built site
  snowglobe pool <dir>                               let every site under dir share one blob
                                                     directory (for hosting several together)
  snowglobe pwa <dir> [--name N] [--short-name N]     make a built site an installable app that works
                                                     offline once it has run (manifest, icons,
                                                     service worker)
  snowglobe agent-pages <dir>                        put every --agent site under dir on the agent
                                                     page, dir/agent/ (runtimes.json, its scripts
                                                     and service worker; after pool and pwa)
  snowglobe pack <dir> [-o site.tar.gz]              pack a built site into one tarball (.tar.gz,
                                                     .tar.zst) to publish on a CDN
  snowglobe bundle <dir | url> [-o FILE]             make the site one executable that runs it with
                     [--target linux|darwin]         no Docker or hypervisor: snowglobe-vm and the
                     [--runtime snowglobe-vm]        site in one file, sandboxed from inside
                                                     (Landlock + seccomp, or Seatbelt). Linux on
                                                     this machine's architecture (the tools
                                                     image's), macOS on Apple silicon (this
                                                     release's), or the snowglobe-vm --runtime
                                                     (or SNOWGLOBE_VM) names
  snowglobe sh <name> [--json] [--timeout S] '<cmd>' run a command on a native instance's shell
                                                     (whatever its app is): its output and exit
                                                     status, or {"exit", "output"} with --json.
                                                     Out of time (300 s), it and everything it
                                                     started are killed (exit 124)
  snowglobe cp <src> <dst>                           copy files or directories in or out of a
                                                     native instance: name:/path on one side
  snowglobe mcp <dir | url> [--name N] [--keep]      serve a site to an agent over MCP (stdio): an
                                                     isolated Linux machine with run_command,
                                                     write_file and read_file tools; no Docker.
                     [--log-dir DIR]                 Logs to the cache's snowglobe/logs/mcp
                                                     (or <name> with --name) unless --log-dir
                     [--cpus N]                      --cpus for a site with no kernel (default:
                                                     the CPUs it was built on, up to this host's)
  snowglobe mcp --daemon                             serve the daemon to an agent over MCP: templates,
                                                     machines, commands and files, snapshots,
                                                     services, builds, fleets, status and events
  snowglobe vm <args>...                             run the snowglobe-vm this snowglobe uses (the one
                                                     it carries, in release builds) with these
                                                     arguments, e.g. snowglobe vm sandbox-check
  snowglobe warm <dir> <reads.json ...>              add the files runs recorded (run
                                                     --record-reads) to the site's warm pack
  snowglobe learn <dir | image | site>... -o FILE   make an extender (or add to it): what the JIT
                  [--programs DIR] [--run CMD]...    compiled running training programs, for sites
                  [--kernel none] [--builder B]      built with --extender FILE to compile at once.
                                                     Programs are the executable files of the
                                                     source's learn/ directory (or DIR), each run in
                                                     a machine of its own, and --run's commands
  snowglobe run [dir | url] [--name N] [--detach]    run a built site, sandboxed: in a container
                [--runtime docker|native]            (docker, the default) or natively with no
                                                     Docker (native: snowglobe-vm sandboxes itself;
                                                     SNOWGLOBE_RUNTIME sets the default):
                                                     a session in a terminal; with stdin piped,
                                                     each line is typed in as a command. The site
                                                     can be a directory, a tarball, a tarball URL
                                                     or a deployed site's URL (fetched and cached
                                                     first; the sandbox stays offline).
                                                     -p 8000:8000 forwards a host port to a guest
                                                     port (127.0.0.1 unless IP:HOST:GUEST); needs a
                                                     site built with --network fetch
                                                     --record-reads FILE writes every file the guest
                                                     reads, for warm (drive it from outside with -p:
                                                     an API's test suite, say)
                                                     --tunnel [HOST:]PORT=URL replaces the site's
                                                     tunnels (a local proxy, say); --allow-private
                                                     lets the guest reach this machine's services
                                                     --extender FILE|URL
                  what earlier runs of the image's programs taught the JIT (snowglobe learn), for
                  the page and native runs to compile the same code whole at once. Of another
                  build of a program, it does nothing. Repeatable
  --jit on|off over the site's own choice
                                                     --cpus N for a site with no kernel: its
                                                     threads on N CPUs at once (default: as many
                                                     as it was built on)
                                                     --max-runtime 30m ends the run after that long
                                                     (exit 124), --stop-file PATH once PATH exists
                                                     (exit 143): the job running in the guest is
                                                     killed, its whole process session; --log-dir
                                                     DIR keeps console.log, serial.log and
                                                     events.jsonl (jobs, how the run ended). A named
                                                     native instance logs to the cache's
                                                     snowglobe/logs/<name>, kept after it stops
                                                     --fork (with --detach --name, native): every
                                                     snowglobe sh on it runs in a fresh copy of the
                                                     restored machine, forked in milliseconds and
                                                     sharing its memory; nothing one command does
                                                     is seen by the next, and sh is all it takes
  snowglobe exec <name> <command>                    type a command into a running instance and
                                                     print what it printed
  snowglobe attach <name>                            join a running instance (ctrl-] detaches)
  snowglobe stop <name>                              throw a running instance away (native: it
                                                     kills its job and logs why it stopped first)
  snowglobe ps                                       list running instances (and the daemon's machines)
  snowglobe daemon [--listen ADDR --token-file F]    the orchestrator: keeps templates and the
                   [--memory 8G] [--wait 30s] [--detach]
                                                     (--detach: in the background, its log in
                                                     daemon.log beside the socket)
                                                     machines forked from them, with an HTTP/JSON
                                                     API on a Unix socket in the user cache (and
                                                     on ADDR for requests bearing the token). sh,
                                                     cp, exec, attach, stop and ps reach its
                                                     machines through it (SNOWGLOBE_DAEMON points
                                                     at another: http://HOST:PORT, with
                                                     SNOWGLOBE_DAEMON_TOKEN). --memory caps what
                                                     its servers and machines take together: a
                                                     machine that doesn't fit waits --wait for
                                                     room, then is refused. Its servers and
                                                     machines end with it, a crash included;
                                                     started again, it restores its templates
                   [--tls-cert F --tls-key F]        ADDR other hosts reach needs TLS (or
                   [--insecure-listen]               --insecure-listen). Requests on ADDR name
                   [--site-root DIR]...              no path of this host but sites they uploaded
                   [--remote-allow-private]          (template add and apply upload a local one)
                                                     and --site-root DIRs, fetch URLs on public
                                                     addresses only, pull from registries on
                                                     public addresses only, and give machines no
                                                     private egress, unless --remote-allow-private
                   [--mode full|provider]            full (the default) does all of it. provider
                   [--cache-size 20G]                is a template provider: it builds images,
                   [--build-timeout 30m]             Dockerfiles and build contexts into sites for
                   [--max-context 1G]                the page and gives each back packed (snowglobe
                   [--max-artifact 8G]               provide), and nothing else: no templates,
                                                     machines, jobs, snapshots, services, links,
                                                     ports, fleets, events or MCP, on the socket or
                                                     ADDR. Its builds have no kernel unless asked.
                                                     What was built of the same input (an image's
                                                     digest, a Dockerfile's or context's content)
                                                     with the same options is built once: the
                                                     artifacts are kept up to --cache-size, those
                                                     asked for longest ago let go of first. A build
                                                     may run --build-timeout (a provider's: 30m),
                                                     be sent --max-context, and pack --max-artifact
  snowglobe daemon stop                              stop the daemon, and everything it started
  snowglobe provide <image | Dockerfile dir |        build it into a site for the page on the daemon
                     Dockerfile> [-o site.tar.zst]   ($SNOWGLOBE_DAEMON, or this host's; a provider
                   [--kernel none|linux]             or a full one) and download it packed (-o
                   [--network fetch] [--cpus N]      .tar.zst or .tar.gz), printing its sha256 and
                   [--memory MB] [--name N]          size: a directory is sent as the build's
                                                     context, a file is the Dockerfile. The build's
                                                     log streams as it builds; built already, the
                                                     artifact comes at once. A provider builds with
                                                     no kernel unless --kernel linux.
                                                     The artifact is a static site: unpack it at
                                                     any path of a static host or CDN. It needs
                                                     .wasm served as application/wasm, .js as
                                                     text/javascript and .json as application/json;
                                                     a site on several CPUs makes itself
                                                     cross-origin isolated with its service worker
                                                     (sw.js, served from the site's directory), so
                                                     the host needs no COOP/COEP headers, but must
                                                     not send ones that forbid it
  snowglobe template add <site> [--name T]           restore a site once, for machines to be forked
                     [--max-machines N]              from; template ls lists them, template rm T
                     [--snapshot S] [--idle 30m]     removes one and its machines. --snapshot
                     [--warm CMD]... [--warm-runs N] restores a saved machine instead of the site;
                     [--start CMD]... [--restart-app]
                                                     --idle stops its server after that long with
                                                     no machine, and the next use restores it.
                                                     --warm runs CMD on the site N times (3) first,
                                                     one-shot and trusted, so the JIT profile its
                                                     jobs start from (read only) has it compiled.
                                                     --start runs CMD in each machine as it comes
                                                     up, before it is used: start servers there, so
                                                     each draws its own randomness (one a snapshot
                                                     kept running repeats it in every machine).
                                                     --restart-app starts the site's app again in
                                                     each machine first (a server its image runs
                                                     is otherwise every machine's same copy)
  snowglobe up <template> [--name N] [-p PORT]...    a machine forked from a template in tens of
                [--label K=V]...                     milliseconds, sharing its memory: it lasts
                                                     until stopped, keeps what it writes, and its
                                                     ports are forwarded (-p 8000 picks a host
                                                     port, -p 8080:8000 or IP:8080:8000 names one);
                                                     --snapshot S starts it from a saved machine;
                                                     --ttl 1h stops it after that long; --egress
                                                     none|https|internet|private narrows its
                                                     network (at most its template's) for every
                                                     job on it
  snowglobe snapshot save <machine> [--name S]       save a machine whole (memory, processes, the
                                                     files it wrote), to start machines from again;
                                                     snapshot ls, snapshot rm S
  snowglobe service add <name> --template T          a template's machines behind host ports the
                [-p [IP:]HOST:GUEST]... [--min 0]    daemon holds: each connection (or sh <name>)
                [--max 1] [--idle 5m]                goes to a replica, started on demand. --min 0
                [--concurrency 10]                   scales to zero: replicas idle for --idle stop,
                [--state discard|keep]               and the next connection starts one in tens of
                                                     milliseconds; --state keep saves the replica
                                                     first and the next one carries on from it
                                                     (one replica). service ls, service rm <name>
                [--health-http PORT[/PATH]]          a health check on each running replica: an
                [--health-status 200-399]            HTTP GET answered with a status in range, or
                [--health-cmd CMD]                   a command in the guest that exits 0; every
                [--health-interval 10s]              --health-interval, unhealthy after
                [--health-failures 3]                --health-failures in a row (after
                [--health-grace 30s]                 --health-grace). --heal replace (default)
                [--heal none|drain|hook|replace]     swaps it for a fresh one, drain takes it out
                [--heal-cmd CMD] [--drain 30s]       of service to look at, hook runs --heal-cmd
                [--wait-ready]                       first, none only says so. Checks never wake
                                                     a service at zero or keep a replica from
                                                     stopping; --wait-ready holds a new replica's
                                                     first connection until it passes. A replica
                                                     that fails its check gets connections only
                                                     when no other can take them. service heal
                                                     <name> starts healing over (after five heals
                                                     in a row with none passing it stops: degraded)
  snowglobe health service|machine|template <name>   change a health check in place, restarting
                [--health-* ... | --none]            nothing. up and template add take the same
                                                     --health-* flags: a machine heals by none or
                                                     hook; a template's check is what its
                                                     services and machines without one take
  snowglobe supervisor add <name>                    restart what fails, as an Elixir supervisor:
                --child KIND/NAME[:RESTART]...       children (service, machine, supervisor) in
                [--strategy one_for_one|             start order; one_for_one restarts the failed
                  one_for_all|rest_for_one]          one, one_for_all all, rest_for_one it and
                [--max-restarts 3]                   those after it. RESTART: permanent, transient
                [--max-seconds 60s]                  (not when its process ends) or temporary.
                                                     Over --max-restarts in --max-seconds it fails
                                                     (its parent decides, or it is degraded).
                                                     supervisor ls, restart <name>, rm <name>
  snowglobe events [--json] [--after SEQ]            the daemon's events: those it kept, then each
                                                     as it happens (machines up and stopped,
                                                     replicas, templates asleep and awake,
                                                     snapshots, admissions refused)
  snowglobe ui [--port 7777] [--no-open]             the daemon in a browser: templates, machines,
               [--start-daemon]                      services, snapshots, builds, metrics and a
                                                     terminal on any machine; on 127.0.0.1 only,
                                                     opened with a link carrying a session token;
                                                     --start-daemon starts a detached daemon first
                                                     when none runs
  snowglobe submit <template> '<cmd>' [--timeout S]  fire and forget: run a command once on a fresh
                 [--env K=V]... [--json]             fork of a template, thrown away after; prints
                                                     the run's id at once
  snowglobe runs [<id> [--wait]] [--json]            the runs submitted, or one's output and exit
                                                     status (--wait: until it ends, exiting with it)
  snowglobe ports [--json]                           the host ports the daemon holds and where each
                                                     leads: machine or service, guest port, open or
                                                     at zero
  snowglobe ports check <port> [--ip IP]             whether a host port is free to forward, or
                                                     which machine, service or program holds it
  snowglobe top [--once] [--every 1s]                the daemon live: memory against its budget,
                                                     templates, services, machines, recent events
  snowglobe apply [-f snowglobe.toml]                get the daemon to what a fleet file says:
                                                     templates (a site, a URL, or a Dockerfile
                                                     directory built first), snapshots (a machine
                                                     set up by commands, saved once ready),
                                                     services and machines; what changed is
                                                     replaced with what is made from it, what is
                                                     gone from the file is removed
  snowglobe diff [-f snowglobe.toml]                 what apply would do
  snowglobe down [-f snowglobe.toml | --name F]      remove everything of the fleet
  snowglobe tools                                    build the tools image (or find it) and print its tag
  snowglobe version

Build flags:
  --out DIR       output directory (default: dist)
  --build-arg NAME=VALUE
                  a Dockerfile ARG for the image's build (repeatable; Dockerfile sources only)
  --cmd CMD       shell command to run on the terminal (default: the image's ENTRYPOINT + CMD)
  --ready TEXT    terminal output that means the app is ready to snapshot
                  (default: once the terminal has been quiet for 5 seconds)
  --title TEXT    page title (default: the source, or --source-name)
  --source-name NAME
                  what the site calls its source (run.json, the default title), when the path
                  built isn't a name to show (a daemon's copy of an uploaded context)
  --memory MB     guest RAM (default: 512, at most 64512; past 3072, a page needs a browser
                  with WebAssembly multi-memory)
  --warm REGEX    extra guest paths to preload, on top of what the guest read
  --network NAME  none (default) or fetch: the guest's plain HTTP requests go out through the
                  browser's fetch(), upgraded to HTTPS on HTTPS pages; servers must allow CORS
  --gpu on|off    programs that use Vulkan may compute on the GPU (the visitor's in the page,
                  the host's natively): the build adds the driver. Needs no network
  --gpu-memory MB the GPU memory the guest's buffers may take (default: 4096 natively, 2048 in
                  the page): a model's weights live there
  --fs-write-limit MB
                  what the guest's writes to its files may keep in the page's memory: past it,
                  they fail with "no space left on device" (default: 2048 with --kernel none, no
                  limit with a kernel). Doesn't apply natively
  --tunnel [HOST:]PORT=URL
                  carry the guest's TCP to HOST:PORT (any name, if HOST is left out) over a
                  WebSocket to URL (ws:// or wss://), as binary messages: websockify, websocat
                  or Neon's wsproxy in front of the service. The only way out for raw TCP in a
                  browser (a database, Redis...). Repeatable; needs --network fetch
  --tunnel-token URL
                  a GET answering with an access token, for tunnel URLs with {token} in them:
                  the page asks it for a fresh one per connection (the snapshot, for one per
                  boot). With a gateway behind the tunnels that holds the real credentials,
                  none is in the page or the guest
  --allow-private let the build's snapshot reach loopback and private addresses (a tunnel
                  endpoint on this machine, say); the page is unaffected
  --exercise CMD  a command to type into the app after the snapshot, recording the files it reads
                  so they're preloaded too; repeatable. The warm pack holds what the restored
                  machine reads (left to settle, then exercised), in the order it first reads
                  it; with no exercises, what booting read as well. A warm-report.json explains
                  the result
  --jit on|off    off keeps armless's interpreter instead of compiling hot guest code, in the
                  page and in snowglobe run: slower, and a smaller machine (default: on)
  --machine JSON  armless's options for the speed of the page's machine, e.g.
                  '{"jit_threshold":8192}': jit_threshold, jit_link, jit_merge, jit_refresh,
                  jit_hints, jit_compact, jit_large_tables, jit_simd, jit_sqrt,
                  jit_smp_stores, long_runs, large_tlb, write_filter, low_memory. Its defaults
                  suit nearly every site; bench/tune.mjs finds what suits this one. Doesn't apply
                  natively
  --kernel none   no guest kernel: the image's command, an aarch64 Linux program, runs on its
                  own, its system calls answered by the machine, in the page and natively.
                  Smaller snapshots; one CPU in the page (the build runs it on --build-cpus at
                  once, and natively it runs on as many). As in a container, the program is
                  pid 1 and reaps orphans, and its hostname is the title's (lowercase, a-z 0-9
                  -); its clocks go on by the time its state was saved for (default: linux)
  --cpus N        guest CPUs, 1 to 8 (default: 1). More than one runs each CPU in its own Web
                  Worker; the page then makes itself cross-origin isolated with a service worker
  --build-cpus N  CPUs to boot and warm up on before the snapshot (default: the larger of --cpus
                  and 4); the extra ones go offline first, so build time doesn't depend on --cpus.
                  Programs that size thread pools at start (the BEAM's schedulers) keep N
  --builder B     docker (default) or native: no Docker at all, from an image reference
                  (pulled from its registry) or an image archive (docker save, OCI layout); the
                  boot layer is written rather than built and snowglobe-vm snapshots here
                  (SNOWGLOBE_BUILDER sets the default)
  --sandbox       snapshot for running natively (run, bundle) rather than in a page: the guest
                  keeps its file cache, and exercises (optional) run before the snapshot
  --memory-limits boot the guest with its kernel's memory cgroup controller, so a job may ask
                  for memory_limit_mb (off: such a job fails, saying so; fork-heavy jobs run
                  ~5% faster). cpus_limit and pids_limit work either way
  --compress fast|small  the snapshot's compression: fast (seconds quicker, a quarter larger) or
                  small, for a site to publish (default: small in CI, fast otherwise;
                  SNOWGLOBE_COMPRESS sets it)
  --no-chunks    store every guest file in one blob, however large (default: files of 2 MiB
                  and more are split into content-defined chunks, so a read fetches only what it
                  covers and sites share identical chunks; the page then needs armless 0.3.0)
  --agent         make the machine one of the agent page's (snowglobe agent-pages: /agent/,
                  every runtime in one page, each machine in a Web Worker): agents run
                  commands in it and copy files between machines, by its form,
                  window.snowglobeAgent and WebMCP tools (list_runtimes, run_command,
                  job_status, cancel_job, write_file, copy_file, open_preview). Its page
                  links there. Labels snowglobe.agent-purpose and snowglobe.agent-sample
                  describe it there; snowglobe.agent-watch=DIR has the page show the files
                  each command changed in DIR, with diffs. On several CPUs, the agent page
                  is cross-origin isolated for it (its service worker); off by default
  --agent-exposed-to ORIGIN
                  also share the WebMCP tools with this origin (https://host); repeatable.
                  Default: none, only the page's own

An image can carry its own settings as labels, which flags override:
  LABEL snowglobe.ready="iex(1)> " snowglobe.title="My app" snowglobe.memory="256" \
        snowglobe.exercise='["h Enum.map", "Task.async(fn -> 1 end)"]'
  LABEL snowglobe.network="fetch" snowglobe.cpus="2" snowglobe.build-cpus="2"
  LABEL snowglobe.jit="off" snowglobe.kernel="none"
  LABEL snowglobe.extender='["/usr/share/python.ext"]'   (paths in the image)
  LABEL snowglobe.tunnels='["db.internal:5432=wss://db-proxy.example.com/"]'
  LABEL snowglobe.agent="true" snowglobe.agent-exposed-to='["https://agent.example"]'

The image must be 64-bit ARM Alpine: FROM alpine (multi-arch; snowglobe builds it for arm64)
or arm64v8/alpine. Docker is the only requirement. On an x86 host, building arm64 images needs
QEMU's binfmt handlers (Docker Desktop has them; on Linux:
docker run --privileged --rm tonistiigi/binfmt --install arm64).

With --network fetch, the guest's HTTP, HTTPS and WebSockets go out through the browser's fetch()
and WebSocket on the page (servers must allow CORS), and straight out of "snowglobe run"'s
container (through the proxy in HTTPS_PROXY/HTTP_PROXY/NO_PROXY if set, trusting SSL_CERT_FILE).
`

func main() {
	if version == "" {
		version = moduleVersion()
	}
	// Started by the daemon (a build): it ends with the daemon, however that ends
	lifeline.Watch(lifeline.Stop)
	os.Exit(run(os.Args[1:]))
}

// run runs the command in args (the program's arguments) and returns its exit status.
func run(args []string) int { //nolint:gocyclo // one case per subcommand: a flat dispatch, read top to bottom
	if len(args) < 1 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}

	// Before anything a command does: help needs no daemon, site or instance
	cmd := askedHelp(args)
	if args[0] == "help" && len(args) > 1 {
		cmd = strings.Join(args[1:], " ")
	}
	if text := synopsis(cmd); cmd != "" && text != "" {
		fmt.Print(text)
		return 0
	}

	var err error
	switch args[0] {
	case "build":
		err = runBuild(args[1:])
	case "serve":
		err = runServe(args[1:])
	case "pool":
		err = runPool(args[1:])
	case "agent-pages":
		err = runAgentPages(args[1:])
	case "pwa":
		err = runPWA(args[1:])
	case "run":
		err = runRun(args[1:])
	case "pack":
		err = runPack(args[1:])
	case "bundle":
		err = runBundle(args[1:])
	case "warm":
		err = runWarm(args[1:])
	case "learn":
		err = runLearn(args[1:])
	case "exec":
		if len(args) < 3 {
			err = errors.New("exec takes an instance name and a command")
		} else {
			err = instance.Exec(args[1], args[2:])
		}
	case "sh":
		err = runSh(args[1:])
	case "cp":
		if len(args) != 3 {
			err = errors.New("cp takes a source and a destination, one of them name:/path in an instance")
		} else {
			err = instance.Copy(args[1], args[2])
		}
	case "mcp":
		err = runMCP(args[1:])
	case "attach":
		if len(args) != 2 {
			err = errors.New("attach takes an instance name")
		} else {
			err = instance.Attach(args[1])
		}
	case "stop":
		if len(args) != 2 {
			err = errors.New("stop takes an instance name")
		} else {
			err = instance.Stop(args[1])
		}
	case "ps":
		if len(args) > 1 {
			err = usageError{errors.New("ps takes no arguments"), "ps"}
		} else {
			err = instance.List()
		}
	case "daemon":
		err = runDaemon(args[1:])
	case "provide":
		err = runProvide(args[1:])
	case "ui":
		err = runUI(args[1:])
	case "ports":
		err = runPorts(args[1:])
	case "submit":
		err = runSubmit(args[1:])
	case "runs":
		err = runRuns(args[1:])
	case "template":
		err = runTemplate(args[1:])
	case "up":
		err = runUp(args[1:])
	case "snapshot":
		err = runSnapshot(args[1:])
	case "service":
		err = runService(args[1:])
	case "supervisor":
		err = runSupervisor(args[1:])
	case "health":
		err = runHealth(args[1:])
	case "events":
		err = runEvents(args[1:])
	case "apply":
		err = runApply(args[1:])
	case "diff":
		err = runDiff(args[1:])
	case "down":
		err = runDown(args[1:])
	case "top":
		err = runTop(args[1:])
	case "tools":
		if len(args) == 3 && args[1] == "kernel" {
			// The kernel archive builds without Docker add (a release asset), built with Docker
			err = boot.BuildKernel(args[2])
			break
		}
		// Build (or find) the tools image and print its tag, e.g. to build it once in CI
		var t *tools.Image
		if t, err = tools.Build(version); err == nil {
			fmt.Println(t.Tag())
		}
	case "version", "--version":
		fmt.Println("snowglobe", version)
		if native.Embedded() {
			fmt.Println("snowglobe-vm: built in")
		}
	case "vm":
		// The snowglobe-vm this snowglobe runs (the one it carries, else the one it finds), with
		// these arguments: snowglobe vm sandbox-check
		vm, verr := native.VM(version, tools.NativeSource(version))
		if verr != nil {
			err = verr
			break
		}
		cmd := exec.CommandContext(context.Background(), vm, args[1:]...) //nolint:gosec // snowglobe vm passes the user's arguments to snowglobe-vm, as it is meant to
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if rerr := cmd.Run(); rerr != nil {
			if x, ok := errors.AsType[*exec.ExitError](rerr); ok {
				return x.ExitCode()
			}
			err = rerr
		}
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}

	if exit, ok := errors.AsType[instance.ExitError](err); ok {
		// The runtime's own exit status (what a piped session or exec ended with)
		return exit.Code
	}
	if err != nil {
		return fail(err)
	}
	return 0
}

func runBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	o := build.Options{}
	fs.StringVar(&o.Out, "out", "dist", "")
	fs.StringVar(&o.Cmd, "cmd", "", "")
	fs.StringVar(&o.Ready, "ready", "", "")
	fs.StringVar(&o.Title, "title", "", "")
	fs.IntVar(&o.Memory, "memory", 0, "")
	fs.StringVar(&o.Warm, "warm", "", "")
	fs.Func("extender", "", func(v string) error { o.Extenders = append(o.Extenders, v); return nil })
	fs.Func("exercise", "", func(v string) error { o.Exercise = append(o.Exercise, v); return nil })
	fs.Func("build-arg", "", func(v string) error { o.BuildArgs = append(o.BuildArgs, v); return nil })
	fs.StringVar(&o.Network, "network", "", "")
	fs.StringVar(&o.GPU, "gpu", "", "")
	fs.IntVar(&o.GPUMemory, "gpu-memory", 0, "")
	fs.IntVar(&o.FSWriteLimit, "fs-write-limit", 0, "")
	fs.Func("tunnel", "", func(v string) error { o.Tunnels = append(o.Tunnels, v); return nil })
	fs.StringVar(&o.TunnelToken, "tunnel-token", "", "")
	fs.BoolVar(&o.AllowPrivate, "allow-private", false, "")
	fs.IntVar(&o.CPUs, "cpus", 0, "")
	fs.BoolVar(&o.Sandbox, "sandbox", false, "")
	fs.BoolVar(&o.MemoryLimits, "memory-limits", false, "")
	fs.StringVar(&o.Compress, "compress", os.Getenv("SNOWGLOBE_COMPRESS"), "")
	fs.StringVar(&o.Builder, "builder", os.Getenv("SNOWGLOBE_BUILDER"), "")
	fs.IntVar(&o.BuildCPUs, "build-cpus", 0, "")
	fs.BoolVar(&o.NoChunks, "no-chunks", false, "")
	fs.BoolVar(&o.Agent, "agent", false, "")
	fs.Func("agent-exposed-to", "", func(v string) error { o.AgentExposedTo = append(o.AgentExposedTo, v); return nil })
	fs.StringVar(&o.JIT, "jit", "", "")
	fs.StringVar(&o.Machine, "machine", "", "")
	fs.StringVar(&o.Kernel, "kernel", "", "")
	fs.StringVar(&o.SourceName, "source-name", "", "")

	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return usageError{errors.New("build takes exactly one source: a directory with a Dockerfile, or an image"), "build"}
	}
	o.Source = positional[0]

	if err := build.Run(o, version); err != nil {
		return err
	}
	ready := o.Out + " is ready to deploy."
	if colored(os.Stdout) {
		ready = "\033[32m" + ready + "\033[0m"
	}
	fmt.Printf("\n%s Preview it with: snowglobe serve %s\n", ready, o.Out)
	return nil
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	port := fs.Int("port", 8000, "")

	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	dir := "dist"
	if len(positional) > 0 {
		dir = positional[0]
	}
	return serve.Run(dir, *port)
}

func runPWA(args []string) error {
	fs := flag.NewFlagSet("pwa", flag.ContinueOnError)
	o := pwa.Options{}
	fs.StringVar(&o.Name, "name", "", "")
	fs.StringVar(&o.ShortName, "short-name", "", "")

	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return errors.New("pwa takes one built site directory")
	}
	o.Site = positional[0]
	if err := pwa.Run(o); err != nil {
		return err
	}
	fmt.Printf("%s is an installable app now: manifest.webmanifest, icons and sw.js added\n", o.Site)
	return nil
}

func runPack(args []string) error {
	fs := flag.NewFlagSet("pack", flag.ContinueOnError)
	out := fs.String("o", "", "")

	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return errors.New("pack takes one built site directory")
	}
	site := positional[0] //nolint:gocritic // the site's path; this function does not use the site package
	if *out == "" {
		*out = filepath.Base(filepath.Clean(site)) + ".tar.gz"
	}
	n, err := pack.Run(site, *out)
	if err != nil {
		return err
	}
	fmt.Printf("%s: %.1f MB. Publish it anywhere and run it with: snowglobe run <its URL>\n", *out, float64(n)/(1<<20))
	return nil
}

func runBundle(args []string) error {
	fs := flag.NewFlagSet("bundle", flag.ContinueOnError)
	out := fs.String("o", "", "")
	runtime := fs.String("runtime", os.Getenv("SNOWGLOBE_VM"), "")
	target := fs.String("target", "linux", "")

	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return errors.New("bundle takes one built site (a directory, a URL or a tarball)")
	}
	site := positional[0] //nolint:gocritic // the site's path; this function does not use the site package
	if *out == "" {
		*out = filepath.Base(filepath.Clean(site))
	}
	switch {
	case remote.IsURL(site):
		if site, err = remote.Fetch(site); err != nil {
			return err
		}
	case remote.IsTarball(site):
		if site, err = remote.Unpack(site); err != nil {
			return err
		}
	}
	// The runtime: snowglobe-vm for the system the bundle will run on (this machine's
	// architecture): --runtime, else the release's, else (Linux) the tools image's
	if *runtime == "" {
		if *target != "linux" && *target != "darwin" {
			return fmt.Errorf("--target %s: linux or darwin", *target)
		}
		var img *native.Image
		if *target == "linux" {
			img = tools.NativeSource(version)
		}
		if *runtime, err = native.For(version, *target, goruntime.GOARCH, img); err != nil {
			return err
		}
	}
	s, err := bundle.Write(site, *runtime, *out)
	if err != nil {
		return err
	}
	fmt.Printf("%s: %.1f MB (runtime %.1f MB, the site and %d guest files %.1f MB)\n"+
		"Run it anywhere it was built for, with no Docker:  ./%s   (echo '...' | ./%s, --detached, -p ...)\n",
		*out, float64(s.Runtime+s.Site)/(1<<20), float64(s.Runtime)/(1<<20), s.Blobs, float64(s.Site)/(1<<20),
		filepath.Base(*out), filepath.Base(*out))
	return nil
}

func runRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	o := instance.Options{Site: "dist"}
	fs.StringVar(&o.Name, "name", "", "")
	fs.BoolVar(&o.Detach, "detach", false, "")
	fs.BoolVar(&o.Fork, "fork", false, "")
	publish := func(v string) error { o.Publish = append(o.Publish, v); return nil }
	fs.Func("p", "", publish)
	fs.Func("publish", "", publish)
	fs.Func("tunnel", "", func(v string) error { o.Tunnels = append(o.Tunnels, v); return nil })
	fs.BoolVar(&o.AllowPrivate, "allow-private", false, "")
	fs.StringVar(&o.RecordReads, "record-reads", "", "")
	fs.StringVar(&o.TunnelToken, "tunnel-token", "", "")
	fs.StringVar(&o.Runtime, "runtime", os.Getenv("SNOWGLOBE_RUNTIME"), "")
	fs.Func("max-runtime", "", func(v string) (err error) { o.MaxRuntime, err = parseDuration(v); return err })
	fs.StringVar(&o.StopFile, "stop-file", "", "")
	fs.StringVar(&o.LogDir, "log-dir", "", "")
	fs.StringVar(&o.JIT, "jit", "", "")
	fs.IntVar(&o.CPUs, "cpus", 0, "")

	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		o.Site = positional[0]
	}
	// A URL or a tarball is fetched or unpacked into the cache first, then run like a directory
	switch {
	case remote.IsURL(o.Site):
		if o.Site, err = remote.Fetch(o.Site); err != nil {
			return err
		}
	case remote.IsTarball(o.Site):
		if o.Site, err = remote.Unpack(o.Site); err != nil {
			return err
		}
	}
	return instance.Run(o, version)
}

func runWarm(args []string) error {
	if len(args) < 2 {
		return errors.New("warm takes a built site and the reads.json files runs recorded")
	}
	s, err := build.Warm(args[0], args[1:])
	if err != nil {
		return err
	}
	fmt.Printf("Recorded %d files: %d new in the warm pack, now %d files, %.1f MB\n",
		s.Recorded, s.Added, s.Files, float64(s.Bytes)/(1<<20))
	return nil
}

// runLearn makes an extender of what training programs, on the sites of images, compile.
func runLearn(args []string) error {
	fs := flag.NewFlagSet("learn", flag.ContinueOnError)
	o := learn.Options{Version: version, Build: build.Options{Compress: "fast"}}
	fs.StringVar(&o.Out, "o", "", "")
	fs.StringVar(&o.Name, "name", "", "")
	fs.StringVar(&o.Programs, "programs", "", "")
	fs.Func("run", "", func(v string) error { o.Run = append(o.Run, v); return nil })
	fs.StringVar(&o.Build.Kernel, "kernel", "", "")
	fs.StringVar(&o.Build.Builder, "builder", os.Getenv("SNOWGLOBE_BUILDER"), "")
	var err error
	if o.Sources, err = parse(fs, args); err != nil {
		return err
	}
	if o.Out == "" || len(o.Sources) == 0 {
		return usageError{errors.New("learn takes what to learn from (Dockerfile directories, images, built sites, extenders), and -o FILE for the extender"), "learn"}
	}
	if o.VM, err = native.VM(version, tools.NativeSource(version)); err != nil {
		return err
	}
	return learn.Learn(o)
}

func runPool(args []string) error {
	if len(args) != 1 {
		return errors.New("pool takes one directory holding the sites to pool")
	}
	stats, err := pool.Run(args[0])
	if err != nil {
		return err
	}
	fmt.Printf("Pooled %d sites: %d files, %d unique, %.0f MB saved\n",
		stats.Sites, stats.Files, stats.Unique, float64(stats.Saved)/(1<<20))
	return nil
}

func runAgentPages(args []string) error {
	if len(args) != 1 {
		return errors.New("agent-pages takes one directory holding the sites")
	}
	runtimes, err := site.WriteAgentPage(args[0])
	if err != nil {
		return err
	}
	if len(runtimes) == 0 {
		return fmt.Errorf("no site built with --agent under %s", args[0])
	}
	for i := range runtimes {
		r := &runtimes[i]
		fmt.Printf("%s/%s/ runs %s (%s)\n", args[0], site.AgentDir, r.Name, r.Title)
	}
	return nil
}

// parseDuration reads a Go duration ("90s", "1h30m") or plain seconds ("90", "2.5")
func parseDuration(v string) (time.Duration, error) {
	if secs, err := strconv.ParseFloat(v, 64); err == nil {
		if secs <= 0 || math.IsInf(secs, 0) || math.IsNaN(secs) {
			return 0, fmt.Errorf("%s: more than 0", v)
		}
		return time.Duration(secs * float64(time.Second)), nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s: a duration (90s, 5m) or seconds", v)
	}
	return d, nil
}

// parse lets flags come before or after positional arguments; the flag package alone stops at
// the first positional one
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	// The flag set prints nothing itself: run says the error once, with the command's synopsis
	fs.SetOutput(io.Discard)
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, usageError{err, fs.Name()}
		}
		args = fs.Args()
		if len(args) == 0 {
			return positional, nil
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}

func runSh(args []string) error {
	fs := flag.NewFlagSet("sh", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "")
	timeout := fs.Float64("timeout", 300, "")
	positional, err := parse(fs, args)
	if err != nil {
		if strings.HasPrefix(err.Error(), "flag provided but not defined") {
			// Most likely the command's own flag: its words were left unquoted
			return fmt.Errorf("%w: quote the command, as in snowglobe sh web 'ls -l'", err)
		}
		return err
	}
	if len(positional) < 2 {
		return errors.New("sh takes an instance name and a command")
	}
	return instance.Shell(positional[0], strings.Join(positional[1:], " "), *asJSON, *timeout)
}

// runMCP serves a site to an agent over MCP: a native instance of it (started here, or one that is
// running), stopped when the agent goes unless --keep.
func runMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	name := fs.String("name", "", "")
	keep := fs.Bool("keep", false, "")
	logDir := fs.String("log-dir", "", "")
	onDaemon := fs.Bool("daemon", false, "")
	cpus := fs.Int("cpus", 0, "")
	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	if *onDaemon {
		if len(positional) != 0 {
			return errors.New("mcp --daemon takes no site: it serves the daemon's")
		}
		c, err := daemonClient()
		if err != nil {
			return err
		}
		if v, err := c.Version(); err == nil && !v.Features.MCP() {
			return fmt.Errorf("the daemon at %s runs in %s mode (%s): mcp --daemon serves a daemon in full mode", c.Addr, v.Mode, v.Features.Says)
		}
		return (&mcp.Daemon{API: c, Version: version, Build: buildSite}).Stdio()
	}
	if len(positional) != 1 {
		return errors.New("mcp takes a built site (a directory, a URL or a tarball)")
	}
	site := positional[0] //nolint:gocritic // the site's path; this function does not use the site package
	if *name == "" {
		*name = fmt.Sprintf("mcp-%d", os.Getpid())
		// Sessions of their own all log to one place (rotated), not a directory each
		if *logDir == "" {
			dir, err := instance.LogsDir("mcp")
			if err != nil {
				return err
			}
			*logDir = dir
		}
	}
	switch {
	case remote.IsURL(site):
		if site, err = remote.Fetch(site); err != nil {
			return err
		}
	case remote.IsTarball(site):
		if site, err = remote.Unpack(site); err != nil {
			return err
		}
	}
	started := false
	if err := instance.Shell(*name, "true", false, 30); err != nil {
		// Not running yet: start it, natively (stdout stays the protocol's)
		if err := instance.Run(instance.Options{Site: site, Name: *name, Detach: true, Runtime: "native", LogDir: *logDir, CPUs: *cpus}, version); err != nil {
			return err
		}
		started = true
	}
	if started && !*keep {
		defer func() { _ = instance.Stop(*name) }()
	}
	title := site
	if data, err := os.ReadFile(filepath.Join(site, "run.json")); err == nil { //nolint:gosec // the site the user gave to serve
		var info struct {
			Title string `json:"title"`
		}
		if json.Unmarshal(data, &info) == nil && info.Title != "" {
			title = info.Title
		}
	}
	return (&mcp.Server{Name: *name, Title: title, Version: version}).Stdio()
}
