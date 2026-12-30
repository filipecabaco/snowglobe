//! Sites with no kernel (`snowglobe build --kernel none`): the app is the image's own program, run
//! on armless with no guest kernel (armless user mode, `armless_user`), from the site's filesystem:
//! a static or dynamically linked program, with the image's environment and working directory, on
//! a terminal. The build runs it to its ready text, its threads on every CPU it builds on at once
//! (armless's `Smp`), and saves the machine (state.bin.zst, as any site: its RAM and filesystem)
//! with the CPUs the site has, and the process (system/user.bin); a run restores both, on the
//! site's CPUs.
//!
//! The program's terminal is the run's console: a terminal `snowglobe run` or an `attach` types
//! into it and sees it. A job (`snowglobe sh`, exec) types its command and a newline, and is done
//! when the program has printed and waits for input again: a REPL's answer, up to its next prompt.
//! `snapshot --user PROGRAM --user ARG ... [--user-env NAME=VALUE ...] [--user-cwd DIR]
//! [--user-hostname NAME]` builds one; a site with system/user.bin runs this way.
//!
//! As a container's: the program is pid 1 and reaps the orphans of its processes (a job's children
//! it left behind, what a killed job started), so none is left a zombie; its hostname is the site's
//! (`hostname`: set at the build, saved in the process). A restore's clocks go on by the time the
//! state was saved for (`asleep`), as a machine's do after a suspend: the site's own state since
//! the build (run.json's saved_at_ms), a machine saved since (`snapshot save`) since its save.

use std::collections::VecDeque;
use std::io::{BufRead, BufReader, IsTerminal, Read, Write};
use std::os::unix::net::{UnixListener, UnixStream};
use std::path::{Path, PathBuf};
use std::sync::mpsc::RecvTimeoutError;
use std::sync::{Arc, Condvar, Mutex, OnceLock};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use armless::jit::profile::Page;
use armless::platform::NativePlatform;
use armless::vm::Vm;
use armless_user::{ExecError, ExecOptions, Process, Smp, Status, StdStreams};
use serde_json::json;

use crate::machine::{self, Activity, Spec};
use crate::site::Site;
use crate::{driver, image, job, term, Args};

const BUILD_TIMEOUT: Duration = Duration::from_secs(300);
/// The environment when the image gives none
const DEFAULT_ENV: [&str; 3] = ["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "TERM=xterm-256color"];
/// A job is done when the program has printed and then waited for input this long
const QUIET: Duration = Duration::from_millis(150);
/// The same for a program with a prompt that is not back: a new one (Python's "..."), or an answer
/// still being worked out, which on a busy host may look like waiting for longer than QUIET
const QUIET_AWAITING_PROMPT: Duration = Duration::from_secs(2);
const DETACH_KEY: u8 = 0x1d; // ctrl-]
/// The hostname of a site whose name has nothing a hostname can keep
const DEFAULT_HOSTNAME: &str = "snowglobe";

/// Whether a site runs in user mode.
pub fn is_user(site: &Site) -> bool {
    site.need("system/user.bin").is_ok()
}

/// `snapshot` in user mode: start the program from the site's filesystem (its blobs served as for
/// a guest), run it on the build's CPUs (`spec.cpus`) until it printed `ready` (or, without one,
/// printed something and went quiet), then save the machine, with the site's CPUs (--cpus), and
/// the process.
pub fn snapshot(args: &Args, system: &Path, spec: &Spec, ready: Option<&str>, argv: &[String]) -> Result<u8, String> {
    let site = Site::system(system);
    let ship: usize = args.get("cpus").unwrap_or("1").parse().map_err(|_| "--cpus: not a number")?;
    let (mut vm, _clock) = machine::new_vm(spec, &site)?;
    let activity = Activity::new(false);
    let _host = machine::host(&vm.board, &site, &spec.network, machine::Net::from_args(args, None)?, &activity);
    // What it reads as it starts: what its restored process has open, wanted first in the page
    *activity.reads.lock().unwrap() = Some(machine::Reads::new());
    let mut env: Vec<String> = args.all("user-env");
    if env.is_empty() {
        env = DEFAULT_ENV.iter().map(|s| s.to_string()).collect();
    }
    if !env.iter().any(|e| e.starts_with("TERM=")) {
        env.push("TERM=xterm-256color".into());
    }
    let cwd = args.get("user-cwd").filter(|c| !c.is_empty()).unwrap_or("/").to_string();
    // On a terminal (a visitor types into it), named after the site; saved in the process, so
    // every restore of it has both
    let opts = ExecOptions { std: StdStreams::Terminal, hostname: Some(hostname(args.get("user-hostname").unwrap_or(""))) };
    eprintln!("Starting {} in user mode (no kernel) on {} CPU(s) ...", argv.join(" "), spec.cpus);
    let started = Instant::now();
    // Its executable and loader may wait on blobs, which the host fetches meanwhile
    let mut p = loop {
        match Process::exec_with(&mut vm.cpus[0], vm.board.clone(), argv, &env, &cwd, &opts) {
            Ok(p) => break p,
            Err(ExecError::Need(_)) if started.elapsed() < BUILD_TIMEOUT => std::thread::sleep(Duration::from_millis(5)),
            Err(e) => return Err(format!("{}: {e}", argv[0])),
        }
    };
    // pid 1 of a container: its orphans go as they end (saved in the process, for the page too)
    p.reap_orphans = true;
    let (cols, rows) = (args.get("cols").and_then(|c| c.parse().ok()).unwrap_or(80), args.get("rows").and_then(|r| r.parse().ok()).unwrap_or(24));
    p.resize(cols, rows);
    let mut console = Vec::new();
    // CPU 0 on this thread, the others on threads of their own, until it's ready; then they put
    // their threads back in the process for the snapshot
    let smp = Smp::new(&mut p);
    let (first, others) = vm.cpus.split_at_mut(1);
    let workers = others.len();
    let cpu = &mut first[0];
    std::thread::scope(|s| -> Result<(), String> {
        for (i, c) in others.iter_mut().enumerate() {
            let smp = &smp;
            s.spawn(move || smp.serve(i + 1, c));
        }
        let up = run_until_ready(&smp, cpu, ready, argv, started, &mut console);
        smp.pause(workers);
        smp.stop();
        up
    })?;
    drop(smp);
    let boot_seconds = started.elapsed().as_secs_f64();
    eprintln!("\nApp ready after {boot_seconds:.2}s (user mode)");
    let process = p.save(&vm.cpus[0]);
    std::fs::write(system.join("user.bin"), &process).map_err(|e| format!("user.bin: {e}"))?;
    // How it was started, for a machine that starts it afresh (`fresh`: a template's restart_app)
    let start = json!({ "argv": argv, "env": env, "cwd": cwd, "hostname": opts.hostname });
    std::fs::write(system.join(START), start.to_string()).map_err(|e| format!("{START}: {e}"))?;
    // The site's CPUs only: the others ran threads that are back in the process, and are off
    let machine = vm.cpus[0].machine.clone();
    for c in ship..spec.cpus {
        machine.power_off(c);
    }
    let state = vm.save_state_cpus(ship.min(spec.cpus))?;
    crate::snapshot::save(system, &state, boot_seconds, &console)?;
    let boot_reads = activity.reads.lock().unwrap().take().unwrap_or_default().into_vec();
    // The exercises, typed in after the snapshot (on CPU 0: what they read is what a visitor's
    // commands would fetch)
    let mut transcript = Vec::new();
    let mut exercise_reads = Vec::new();
    let exercises = args.all("exercise");
    // What the exercises run, for a restore to compile at once: a restored machine has no compiled code
    vm.cpus[0].jit.flush_all();
    if !exercises.is_empty() {
        let smp = Smp::new(&mut p);
        for command in &exercises {
            let (output, reads) = exercise(&smp, &mut vm.cpus[0], &activity, &mut console, command);
            transcript.push(json!({ "command": command, "output": String::from_utf8_lossy(&output) }));
            exercise_reads.push((command.clone(), reads));
        }
        eprintln!();
    }
    // Booting's reads are the restore's: the process holds open what it opened as it started
    crate::snapshot::write_json(&system.join("reads.json"), &crate::snapshot::reads_json(Vec::new(), boot_reads, &exercise_reads))?;
    crate::snapshot::write_json(&system.join("transcript.json"), &json!(transcript))?;
    let profile = vm.cpus[0].jit_profile();
    std::fs::write(system.join("jit-profile.bin"), armless::jit::profile::write(&profile)).map_err(|e| format!("jit-profile.bin: {e}"))?;
    eprintln!("JIT profile: {} pages", profile.len());
    Ok(0)
}

/// One exercise command typed into the program (on CPU 0), run until it is done as a kernel's
/// is (snapshot::exercised: quiet, or back at its prompt): what it printed, and the files it
/// fetched.
fn exercise<H: armless::Host>(smp: &Smp, cpu: &mut armless::cpu::Cpu<H>, activity: &Arc<Activity>, console: &mut Vec<u8>, command: &str) -> (Vec<u8>, Vec<String>) {
    *activity.reads.lock().unwrap() = Some(machine::Reads::new());
    let prompt = crate::snapshot::prompt(console);
    let from = console.len();
    let begun = Instant::now();
    eprint!("\nExercising: {command}");
    smp.lock().input(format!("{command}\r").as_bytes());
    activity.touch();
    loop {
        let status = smp.run(0, cpu, Duration::from_millis(20));
        let out = smp.lock().take_output();
        if !out.is_empty() {
            console.extend_from_slice(&out);
            activity.touch();
        }
        match status {
            Status::Running => activity.touch(),
            Status::Exited(_) | Status::Fault(_) => break,
            Status::Idle(wake) => {
                let most = Duration::from_millis(if smp.lock().waiting_on_blobs() { 1 } else { 20 });
                if smp.lock().waiting_on_blobs() {
                    activity.touch();
                }
                let wait = wake.map_or(most, |w| w.saturating_duration_since(Instant::now()));
                std::thread::sleep(wait.min(most));
            },
        }
        if crate::snapshot::exercised(&console[from..], prompt.as_deref(), activity.idle_for()) || begun.elapsed() >= crate::snapshot::EXERCISE_CAP {
            break;
        }
    }
    let reads = activity.reads.lock().unwrap().take().unwrap_or_default().into_vec();
    eprint!(" ({} files, {:.1}s)", reads.len(), begun.elapsed().as_secs_f64());
    (console[from..].to_vec(), reads)
}

/// Runs the program (CPU 0 here, the others `serve`d) until it printed `ready` (or, without one,
/// printed something and went quiet), and a little longer, its output on stderr and in `console`.
fn run_until_ready<H: armless::Host>(smp: &Smp, cpu: &mut armless::cpu::Cpu<H>, ready: Option<&str>, argv: &[String], started: Instant, console: &mut Vec<u8>) -> Result<(), String> {
    let mut quiet_since = Instant::now();
    loop {
        let status = smp.run(0, cpu, Duration::from_millis(20));
        let out = smp.lock().take_output();
        if !out.is_empty() {
            let _ = std::io::stderr().write_all(&out);
            console.extend_from_slice(&out);
            quiet_since = Instant::now();
        }
        let up = match ready {
            Some(t) => console.windows(t.len()).any(|w| w == t.as_bytes()),
            None => !console.is_empty() && quiet_since.elapsed() > Duration::from_secs(2),
        };
        if up {
            break;
        }
        match status {
            Status::Exited(c) => return Err(format!("{} exited ({c}) before it was ready", argv[0])),
            Status::Fault(f) => return Err(format!("{}: {f}", argv[0])),
            Status::Idle(wake) => {
                // A file's contents on their way come soon (see run)
                let most = Duration::from_millis(if smp.lock().waiting_on_blobs() { 1 } else { 20 });
                let wait = wake.map_or(most, |w| w.saturating_duration_since(Instant::now()));
                std::thread::sleep(wait.min(most));
            },
            Status::Running => {},
        }
        if started.elapsed() > BUILD_TIMEOUT {
            return Err(format!("app not ready after {}s", BUILD_TIMEOUT.as_secs()));
        }
    }
    // A little longer, so that what it prints right after its ready text is in the screen too
    let settle = Instant::now();
    while settle.elapsed() < Duration::from_millis(300) {
        if let Status::Exited(_) | Status::Fault(_) = smp.run(0, cpu, Duration::from_millis(20)) {
            break;
        }
        console.extend(smp.lock().take_output());
    }
    Ok(())
}

/// What the program's thread and the console's clients share.
#[derive(Default)]
pub struct Shared {
    io: Mutex<Io>,
    changed: Condvar,
    /// The site whose program a restart_app starts afresh (`fresh`), and its ready text
    app: Option<(Site, Option<String>)>,
    /// What its terminal showed when the site was saved
    saved: Vec<u8>,
}

impl Shared {
    /// For a machine of `site`, which a restart_app can start its program again in
    pub fn for_site(site: &Site) -> Shared {
        let saved = site.file("system/console.bin").map(|c| c.into_owned()).unwrap_or_default();
        Shared { app: Some((site.clone(), crate::run::ready_text(site))), saved, ..Shared::default() }
    }

    /// The prompt the program waits at: the last line of its terminal, which nothing changed yet
    /// if it printed nothing since the restore (a long run's last screenful is enough)
    fn prompt(&self, io: &Io) -> String {
        let screen = if io.output.is_empty() { &self.saved } else { &io.output };
        shown(&screen[screen.len().saturating_sub(4096)..]).rsplit('\n').next().unwrap_or_default().trim().to_string()
    }
}

/// Why the program's CPUs stopped short of its end: a save asked for (its path and where the answer
/// goes), a restart_app, or what they compiled (where the answer goes)
enum Pause {
    Save(PathBuf, SaveReply),
    Restart(RestartReply),
    Compiled(std::sync::mpsc::Sender<Vec<Page>>),
}

/// Where a restart_app's answer goes
type RestartReply = std::sync::mpsc::Sender<Result<(), String>>;

/// A place the program's output goes as it comes: false when it is gone
type Watcher = Box<dyn FnMut(&[u8]) -> bool + Send>;

/// Where a save's (bytes, ms) or its error goes
type SaveReply = std::sync::mpsc::Sender<Result<(u64, u64), String>>;

#[derive(Default)]
struct Io {
    /// Keys for the terminal, and a new size for it
    input: VecDeque<u8>,
    resize: Option<(u16, u16)>,
    /// Everything the program printed since the restore
    output: Vec<u8>,
    /// When it last printed, when it last worked (ran for a whole turn, or waited for a
    /// file or a sleep to end), and whether it has waited for input since both
    last_output: Option<Instant>,
    last_ran: Option<Instant>,
    waiting: bool,
    /// Where its output goes as it comes too: the terminal of a `snowglobe run`, an attach
    watchers: Vec<Watcher>,
    ended: Option<String>,
    /// Jobs asked for (`snowglobe sh`, cp, mcp's run_command), for the program's thread to start
    /// (`queued`, in `drive`)
    jobs: Vec<Asked>,
    /// A save asked for (`snapshot save`): the machine and the process, to this path
    saves: Vec<(PathBuf, SaveReply)>,
    /// What the CPUs compiled so far, asked for (`run --learn`)
    compiled: Vec<std::sync::mpsc::Sender<Vec<Page>>>,
    /// Restarts of the program asked for (a template's restart_app)
    restarts: Vec<RestartReply>,
}

impl Io {
    /// Whether the command typed at `mark` of the output is done: it printed a newline (a REPL
    /// redraws the line it reads with none, then handles Enter: a newline, its answer and its
    /// prompt), and is back at a prompt like `prompt`, or waits for input, not working, for a
    /// while. That it waits is little to go by: a thread of its own may read the keys (jshell),
    /// and wait for the next while the others work the answer out.
    fn answered(&self, mark: usize, prompt: &str) -> bool {
        let quiet = |at: Option<Instant>, long| at.is_none_or(|t| t.elapsed() >= long);
        let printed = &self.output[mark..];
        if !printed.contains(&b'\n') || !quiet(self.last_output, QUIET) {
            return false;
        }
        let long = if prompt.is_empty() { QUIET } else { QUIET_AWAITING_PROMPT };
        crate::run::back_at_prompt(printed, prompt) || self.waiting && quiet(self.last_output, long) && quiet(self.last_ran, long)
    }
}

/// A job asked for, and where its answer goes
struct Asked {
    req: job::Request,
    answer: std::sync::mpsc::Sender<Result<job::Done, String>>,
    /// When it started: one with a disk limit waits to run alone, and others for it
    started: Arc<OnceLock<Instant>>,
    /// When its turn came and its shell's files were first asked for, and its id: one directory
    /// (whose files stay in the filesystem's tree, emptied), however often it is tried
    tried: Option<(Instant, String)>,
}

/// What a job's shell was started with (`start_job`)
struct Started {
    pid: i64,
    ws: String,
    id: String,
    before: job::Stamps,
    disk: Option<job::DiskLimit<Arc<armless::Board>>>,
    dir: job::JobDir<Arc<armless::Board>>,
    beside: job::Beside,
}

/// A job running beside the program: a shell of its own (`Process::spawn`)
struct Running {
    /// Its id, for the log (as a kernel's job's)
    id: String,
    /// Stopped because the instance is stopping, not out of time
    cancelled: bool,
    pid: i64,
    ws: String,
    begun: Instant,
    deadline: Instant,
    output: Vec<u8>,
    /// When it was told to stop (out of time, or the instance stopping): TERM, then KILL
    stopping: Option<Instant>,
    answer: std::sync::mpsc::Sender<Result<job::Done, String>>,
    /// What it may use (limits.rs; those of the guest's kernel it can't have: there is none)
    limits: crate::limits::Limits,
    /// Stopped for printing more than its output limit
    output_over: bool,
    /// What it printed was cut, whether or not that stopped it
    truncated: bool,
    /// It is over, and its answer waits for the contents of files of its out/ (until then)
    ending: Option<(job::Done, Instant)>,
    /// Its disk limit, lifted, and its own directory, emptied, when the job goes
    disk: Option<job::DiskLimit<Arc<armless::Board>>>,
    dir: Option<job::JobDir<Arc<armless::Board>>>,
    _beside: job::Beside,
    /// Its memory and CPU time, watched (`Guard::from_now` for a machine's job)
    guard: crate::limits::Guard,
    /// Set when its client goes: stopped, as when the instance stops
    cancel: Arc<std::sync::atomic::AtomicBool>,
    /// What its out/ held before it started (a workdir's), which isn't its result
    before: job::Stamps,
}

/// How long a job told to stop gets before it is killed
const JOB_KILL_GRACE: Duration = Duration::from_secs(3);
/// How long a job's shell may wait for its files (the site's, fetched as they are first read)
const SHELL_WAIT: Duration = Duration::from_secs(30);

/// The CPUs a site with no kernel runs on natively: --cpus, or as many as it was built on, as many
/// as the host has at most (a page has one; the snapshot is of one, the others start empty).
pub fn cpus_for(args: &Args, site: &Site, spec: &Spec) -> Result<usize, String> {
    let built = crate::run::site_spec(site)?.0["build_cpus"].as_u64().unwrap_or(1) as usize;
    let cores = std::thread::available_parallelism().map_or(1, |n| n.get());
    match args.get("cpus") {
        Some(n) => n.parse::<usize>().ok().filter(|n| (1..=8).contains(n)).ok_or_else(|| "--cpus: 1 to 8".to_string()),
        None => Ok(built.min(cores).max(spec.cpus)),
    }
}

/// A machine of a site with no kernel saved with `save_machine`: its state (zstd) and its
/// process, read from `path` and `path`.user. Read before a sandbox closes, when it is outside
/// what the sandbox reads (a daemon's snapshot).
pub struct Saved {
    machine: Vec<u8>,
    process: Vec<u8>,
    /// When it was saved: its process's file's time (`save_machine` writes it whole at the save;
    /// the daemon moves and links it, which keep the time)
    saved_at: Option<SystemTime>,
}

impl Saved {
    pub fn read(path: &Path) -> Result<Saved, String> {
        let user = user_path(path);
        Ok(Saved {
            machine: std::fs::read(path).map_err(|e| format!("{}: {e}", path.display()))?,
            process: std::fs::read(&user).map_err(|e| format!("{}: {e}", user.display()))?,
            saved_at: std::fs::metadata(&user).and_then(|m| m.modified()).ok(),
        })
    }
}

/// The hostname a site's program has: its name (`name`), lowercased, each run of what a hostname
/// can't have (anything but a-z, 0-9 and -) a `-`, no `-` at either end, at most 63 bytes (a
/// label's most; armless takes 64). "snowglobe" when nothing is left.
pub fn hostname(name: &str) -> String {
    let mut h = String::new();
    for c in name.chars().flat_map(char::to_lowercase) {
        if c.is_ascii_lowercase() || c.is_ascii_digit() {
            h.push(c);
        } else if !h.is_empty() && !h.ends_with('-') {
            h.push('-');
        }
    }
    h.truncate(63);
    let h = h.trim_matches('-');
    if h.is_empty() { DEFAULT_HOSTNAME.to_string() } else { h.to_string() }
}

/// Milliseconds since the epoch (0 before it), as run.json's saved_at_ms says when a site's state
/// was saved.
pub fn epoch_ms(t: SystemTime) -> u64 {
    t.duration_since(UNIX_EPOCH).map_or(0, |d| d.as_millis() as u64)
}

/// How long a state saved at `saved_at` has been saved for at `now`: what a restore's clocks go on
/// by (armless's `Process::restore`). None when it isn't known (a site built before snowglobe
/// recorded it), or a save in the future (another host's clock ahead of this one's): no time.
pub fn asleep(saved_at: Option<SystemTime>, now: SystemTime) -> Duration {
    saved_at.and_then(|t| now.duration_since(t).ok()).unwrap_or(Duration::ZERO)
}

/// When the site's own state was saved: run.json's saved_at_ms (a site built before it was
/// recorded has none).
fn site_saved_at(site: &Site) -> Option<SystemTime> {
    let info: serde_json::Value = serde_json::from_slice(&site.file("run.json")?).ok()?;
    info["saved_at_ms"].as_u64().map(|ms| UNIX_EPOCH + Duration::from_millis(ms))
}

/// A site with no kernel restored: its machine on `spec.cpus` CPUs (from the site's snapshot, on
/// its RAM image when there is one, or from a machine `saved`) and its program's process, its
/// clocks gone on by the time the state was saved for (also returned), reaping its orphans. `jit`:
/// compile hot code now (not in a process that forks: its children turn it on).
pub fn restore(site: &Site, spec: &Spec, image: Option<image::Image>, saved: Option<Saved>, jit: bool) -> Result<(Vm<NativePlatform>, Process, Duration), String> {
    let (ram, without_pages) = image.filter(|_| saved.is_none()).map(|i| (i.ram, i.state)).unzip();
    let (mut vm, _clock) = machine::new_vm_on(spec, site, jit, ram)?;
    let saved_at = match &saved {
        Some(s) => s.saved_at,
        None => site_saved_at(site),
    };
    let process = match saved {
        Some(saved) => {
            vm.load_state(&zstd::stream::decode_all(&saved.machine[..]).map_err(|e| e.to_string())?)?;
            saved.process
        },
        None => {
            match without_pages {
                Some(state) => vm.load_state(&state)?,
                None => {
                    let state = site.need("system/state.bin.zst")?;
                    vm.load_state(&zstd::stream::decode_all(&state[..]).map_err(|e| e.to_string())?)?;
                },
            }
            site.need("system/user.bin")?.to_vec()
        },
    };
    let asleep = asleep(saved_at, SystemTime::now());
    let mut p = Process::restore(&mut vm.cpus[0], Some(vm.board.clone()), &process, asleep)?;
    // A site built before its program reaped them (its state says no) reaps them too
    p.reap_orphans = true;
    Ok((vm, p, asleep))
}

/// The site's program started afresh on `vm`, a machine restored from the site's snapshot or a
/// machine saved of it (its filesystem as that left it; armless gives the program memory that is
/// zero), as the snapshot started it (`START`), and run until it printed the site's ready text
/// (`ready`), with what it printed. A process with nothing of the saved one's memory, so a random
/// state of its own: a template's restart_app. A site built before `START` was recorded is
/// refused.
pub fn fresh(vm: &mut Vm<NativePlatform>, site: &Site, ready: Option<&str>) -> Result<(Process, Vec<u8>), String> {
    let start = site
        .file(&format!("system/{START}"))
        .ok_or("restart_app: the site was built before snowglobe recorded how its program starts: build it again")?;
    let start: serde_json::Value = serde_json::from_slice(&start).map_err(|e| format!("{START}: {e}"))?;
    let strings = |k: &str| -> Vec<String> {
        start[k].as_array().map(|a| a.iter().filter_map(|v| v.as_str().map(String::from)).collect()).unwrap_or_default()
    };
    let (argv, env) = (strings("argv"), strings("env"));
    if argv.is_empty() {
        return Err(format!("{START}: no program"));
    }
    let cwd = start["cwd"].as_str().unwrap_or("/");
    let opts = ExecOptions { std: StdStreams::Terminal, hostname: start["hostname"].as_str().map(String::from) };
    let started = Instant::now();
    let mut p = loop {
        match Process::exec_with(&mut vm.cpus[0], vm.board.clone(), &argv, &env, cwd, &opts) {
            Ok(p) => break p,
            Err(ExecError::Need(_)) if started.elapsed() < BUILD_TIMEOUT => std::thread::sleep(Duration::from_millis(5)),
            Err(e) => return Err(format!("{}: {e}", argv[0])),
        }
    };
    p.reap_orphans = true;
    let mut console = Vec::new();
    let smp = Smp::new(&mut p);
    let (first, others) = vm.cpus.split_at_mut(1);
    let workers = others.len();
    let cpu = &mut first[0];
    std::thread::scope(|s| -> Result<(), String> {
        for (i, c) in others.iter_mut().enumerate() {
            let smp = &smp;
            s.spawn(move || smp.serve(i + 1, c));
        }
        let up = run_until_ready(&smp, cpu, ready, &argv, started, &mut console);
        smp.pause(workers);
        smp.stop();
        up
    })?;
    drop(smp);
    Ok((p, console))
}

/// Where a site with no kernel says how its program was started (argv, env, cwd, hostname), in
/// its system directory beside user.bin
const START: &str = "user-start.json";

/// Where a saved machine's process goes, beside the machine's state
fn user_path(machine: &Path) -> PathBuf {
    let mut p = machine.as_os_str().to_owned();
    p.push(".user");
    PathBuf::from(p)
}

/// The machine of a site with no kernel to `path` (zstd, as a machine with a kernel's: one CPU, the
/// program's threads all in the process) and its process to `path`.user, from which a fork
/// server starts a machine again (`spawn` with a `state`). Every CPU but the first is stopped (its
/// thread back in the process: `Smp::pause`), and powered off for the save.
fn save_machine(vm: &mut Vm<NativePlatform>, p: &mut Process, path: &Path) -> Result<(u64, u64), String> {
    let begun = Instant::now();
    let process = p.save(&vm.cpus[0]);
    let machine_ = vm.cpus[0].machine.clone();
    for c in 1..vm.cpus.len() {
        machine_.power_off(c);
    }
    let state = vm.save_state_cpus(1)?;
    let data = zstd::stream::encode_all(&state[..], 3).map_err(|e| e.to_string())?;
    // Whole or not at all: a reader never sees half of either
    let write = |to: &Path, bytes: &[u8]| -> Result<(), String> {
        let tmp = to.with_extension(format!("tmp{}", std::process::id()));
        std::fs::write(&tmp, bytes).map_err(|e| format!("{}: {e}", tmp.display()))?;
        std::fs::rename(&tmp, to).map_err(|e| format!("{}: {e}", to.display()))
    };
    write(&user_path(path), &process)?;
    write(path, &data)?;
    Ok(((data.len() + process.len()) as u64, begun.elapsed().as_millis() as u64))
}

/// `run` in user mode, once `run` has confined the process and set up its driver: restore the
/// machine (on the snapshot's RAM image, shared with every machine restored from it, as for any
/// site) and the process, serve the site's blobs, and connect the program's terminal to the
/// console's clients.
/// `env_file`: --env-file's variables, read before the sandbox took the file away, for a job.
#[allow(clippy::too_many_arguments)]
pub fn run(args: &Args, site: &Site, spec: &Spec, title: &str, image: Option<image::Image>, socket: &str, started: Instant, env_file: Vec<(String, String)>) -> Result<u8, String> {
    let spec = &Spec { cpus: cpus_for(args, site, spec)?, ..spec.clone() };
    let (mut vm, mut p, asleep) = restore(site, spec, image, None, true)?;
    let activity = Activity::new(false);
    let info = crate::run::site_spec(site)?.0;
    let host = Arc::new(machine::host(&vm.board, site, &spec.network, machine::Net::from_args(args, Some(&info["tunnels"]))?, &activity));
    // -p: each connection a TCP connection from the guest's router to the guest port, as for a site
    // with a kernel
    for f in args.all("forward") {
        let (addr, listen, guest) = crate::run::forward(&f)?;
        let l = std::net::TcpListener::bind((addr.as_str(), listen)).map_err(|e| format!("{addr}:{listen}: {e}"))?;
        let host = host.clone();
        std::thread::spawn(move || {
            for stream in l.incoming().flatten() {
                host.forward(stream, guest);
            }
        });
    }
    crate::log::event("restored", json!({ "ms": started.elapsed().as_millis() as u64, "user_mode": true, "asleep_ms": asleep.as_millis() as u64 }));
    // SNOWGLOBE_USER_TRACE=1: every syscall of the program, on stderr (a run that isn't detached)
    p.trace = std::env::var_os("SNOWGLOBE_USER_TRACE").is_some();
    if std::env::var_os("SNOWGLOBE_TIMING").is_some() {
        eprintln!("timing: restored in {:.0} ms (user mode)", started.elapsed().as_secs_f64() * 1e3);
    }

    let shared = Arc::new(Shared::for_site(site));

    // A job (--workspace, a bundle as a job runner): the workspace in, the command run beside the
    // program, out/ back and its status the run's, as with a kernel
    if let Some(ws) = args.get("workspace") {
        let command = args.get("cmd").ok_or("--workspace needs --cmd COMMAND")?.to_string();
        let mut env = args
            .all("env")
            .iter()
            .map(|kv| kv.split_once('=').map(|(k, v)| (k.to_string(), v.to_string())))
            .collect::<Option<Vec<_>>>()
            .ok_or("--env takes NAME=VALUE")?;
        env.extend(env_file);
        let timeout = job::timeout_flag(args.get("timeout"))?;
        let dir = PathBuf::from(ws);
        let w = job::Workspace { dir: dir.clone(), command, env, timeout, limits: crate::limits::Limits::from_args(args)? };
        let rx = ask_job(&shared, w.request()?);
        let (learn, io) = (args.get("learn").map(PathBuf::from), shared.clone());
        std::thread::spawn(move || {
            let code = match rx.recv() {
                Ok(Ok(done)) => {
                    job::write_out(&dir, &done.out);
                    let mut out = std::io::stdout();
                    let _ = out.write_all(&done.output);
                    let _ = out.flush();
                    if let Some(file) = learn {
                        let (tx, rx) = std::sync::mpsc::channel();
                        io.io.lock().unwrap().compiled.push(tx);
                        io.changed.notify_all();
                        crate::extender::add(&file, &rx.recv().unwrap_or_default());
                    }
                    let code = crate::limits::exit_code(&done);
                    crate::limits::say_why(&done, timeout);
                    crate::limits::write_status(&done, code);
                    code
                },
                Ok(Err(e)) => {
                    eprintln!("snowglobe: {e}");
                    crate::limits::write_status_error(&e);
                    1
                },
                Err(_) => 1,
            };
            std::process::exit(driver::end("end", code) as i32);
        });
        let ended = drive(&mut vm, &mut p, &shared);
        eprintln!("snowglobe: the program stopped before its job ended: {ended}");
        return Ok(driver::end("guest-stopped", 1));
    }

    let _ = std::fs::remove_file(socket);
    let listener = UnixListener::bind(socket).map_err(|e| format!("{socket}: {e}"))?;
    listen(shared.clone(), host.clone(), listener);
    let secs = started.elapsed().as_secs_f64();
    if args.has("detached") {
        println!("restored {title} in {secs:.1}s (user mode)");
        let _ = std::io::stdout().flush();
    } else if std::io::stdin().is_terminal() && std::io::stdout().is_terminal() {
        // The program's terminal is this one: keys in, screen out, its size followed
        eprint!("\x1b[2m{title}: restored in {secs:.1}s · user mode · ctrl-] quits\x1b[0m\r\n");
        term::raw();
        if let Some((cols, rows)) = term::size() {
            p.resize(cols, rows);
        }
        shared.io.lock().unwrap().watchers.push(Box::new(|b| {
            let mut out = std::io::stdout();
            out.write_all(b).and_then(|_| out.flush()).is_ok()
        }));
        let s = shared.clone();
        std::thread::spawn(move || {
            let mut buf = [0u8; 4096];
            let mut last = term::size();
            loop {
                let n = std::io::stdin().read(&mut buf).unwrap_or(0);
                if n == 0 || buf[..n].contains(&DETACH_KEY) {
                    term::restore();
                    std::process::exit(driver::end("end", 0) as i32);
                }
                let size = term::size();
                let mut io = s.io.lock().unwrap();
                if size != last {
                    io.resize = size;
                    last = size;
                }
                io.input.extend(&buf[..n]);
                s.changed.notify_all();
            }
        });
    } else {
        // Piped (`printf 'cmd\n' | snowglobe run site`, as CI checks a site): each line is typed
        // as a job's is, once the answer to the one before is in, and what it printed goes to
        // stdout as with a kernel (run's command_output): the screen it drew, without the line's
        // echo and the prompt after it. The run ends after the last answer
        let s = shared.clone();
        std::thread::spawn(move || {
            // The program's prompt: the one it waits at, then the last line of each answer
            let mut prompt = s.prompt(&s.io.lock().unwrap());
            let mut out = std::io::stdout();
            for line in std::io::stdin().lock().lines() {
                let Ok(line) = line else { break };
                let mut io = s.io.lock().unwrap();
                let mark = io.output.len();
                io.input.extend(line.as_bytes());
                io.input.push_back(b'\n');
                io.waiting = false;
                s.changed.notify_all();
                let begun = Instant::now();
                loop {
                    if io.answered(mark, &prompt) || io.ended.is_some() {
                        break;
                    }
                    if begun.elapsed() > BUILD_TIMEOUT {
                        eprintln!("snowglobe: no answer to {line:?} after {}s", BUILD_TIMEOUT.as_secs());
                        break;
                    }
                    io = s.changed.wait_timeout(io, QUIET).unwrap().0;
                }
                let printed = shown(&io.output[mark..]);
                drop(io);
                let (answer, next) = crate::run::command_output(&printed, &line, &prompt);
                if let Some(p) = next {
                    prompt = p;
                }
                let _ = out.write_all(&answer);
                let _ = out.flush();
            }
            std::process::exit(driver::end("end", 0) as i32);
        });
    }

    let ended = drive(&mut vm, &mut p, &shared);
    term::restore();
    eprintln!("snowglobe: the program stopped: {ended}");
    Ok(driver::end("guest-stopped", 0))
}

/// The control socket of a site with no kernel, on threads of its own, one per client.
pub fn listen(shared: Arc<Shared>, host: Arc<armless::native::NativeHost>, listener: UnixListener) {
    std::thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            let (shared, host) = (shared.clone(), host.clone());
            std::thread::spawn(move || serve(&shared, &host, stream));
        }
    });
}

/// The program, until it ends (what it ended with): CPU 0 on this thread, the others on threads
/// of their own; input in, output out, jobs started and answered. A save stops the other CPUs (their
/// threads back in the process), saves, and starts them again.
pub fn drive(vm: &mut Vm<NativePlatform>, p: &mut Process, shared: &Arc<Shared>) -> String {
    let board = vm.board.clone();
    let mut running: Vec<Running> = Vec::new();
    let mut queued: VecDeque<Asked> = VecDeque::new();
    loop {
        let (ended, pause) = stretch(vm, p, &board, shared, &mut running, &mut queued);
        if let Some(ended) = ended {
            // The jobs still running end with it, and those not started
            let why = format!("the program stopped: {ended}");
            for j in running {
                j.end_with(&why);
            }
            let mut io = shared.io.lock().unwrap();
            io.ended = Some(ended.clone());
            for a in queued.into_iter().chain(io.jobs.drain(..)) {
                let _ = a.answer.send(Err(why.clone()));
            }
            for (_, answer) in io.saves.drain(..) {
                let _ = answer.send(Err(format!("the program stopped: {ended}")));
            }
            for answer in io.restarts.drain(..) {
                let _ = answer.send(Err(format!("the program stopped: {ended}")));
            }
            shared.changed.notify_all();
            return ended;
        }
        match pause {
            Some(Pause::Save(path, answer)) => {
                let _ = answer.send(save_machine(vm, p, &path));
            },
            Some(Pause::Compiled(answer)) => {
                let _ = answer.send(vm.cpus.iter().flat_map(|c| c.jit_profile()).collect());
            },
            Some(Pause::Restart(answer)) => {
                let _ = answer.send(restart(vm, p, shared, &mut running));
            },
            None => {},
        }
    }
}

/// The program on every CPU until it ends (Some: what with) or a save or a restart is asked for
/// (every thread back in the process).
#[allow(clippy::type_complexity)]
fn stretch(
    vm: &mut Vm<NativePlatform>,
    p: &mut Process,
    board: &Arc<armless::Board>,
    shared: &Arc<Shared>,
    running: &mut Vec<Running>,
    queued: &mut VecDeque<Asked>,
) -> (Option<String>, Option<Pause>) {
    let smp = Smp::new(p);
    let (first, others) = vm.cpus.split_at_mut(1);
    let workers = others.len();
    let cpu = &mut first[0];
    std::thread::scope(|scope| {
        for (i, c) in others.iter_mut().enumerate() {
            let smp = &smp;
            scope.spawn(move || smp.serve(i + 1, c));
        }
        let out = loop {
            {
                let mut io = shared.io.lock().unwrap();
                if let Some((path, answer)) = (!io.saves.is_empty()).then(|| io.saves.remove(0)) {
                    break (None, Some(Pause::Save(path, answer)));
                }
                if let Some(answer) = io.compiled.pop() {
                    break (None, Some(Pause::Compiled(answer)));
                }
                if let Some(answer) = (!io.restarts.is_empty()).then(|| io.restarts.remove(0)) {
                    break (None, Some(Pause::Restart(answer)));
                }
                let resize = io.resize.take();
                let pending: Vec<u8> = io.input.drain(..).collect();
                let asked = std::mem::take(&mut io.jobs);
                drop(io);
                let mut p = smp.lock();
                if let Some((cols, rows)) = resize {
                    p.resize(cols, rows);
                }
                if !pending.is_empty() {
                    p.input(&pending);
                }
                queued.extend(asked);
                start_jobs(&mut p, board, running, queued);
                running.retain_mut(|j| !follow_job(&mut p, board, j));
            }
            smp.poke();
            let status = smp.run(0, cpu, Duration::from_millis(10));
            let out = smp.lock().take_output();
            let mut io = shared.io.lock().unwrap();
            if !out.is_empty() {
                io.output.extend_from_slice(&out);
                // The app's terminal, in console.log as with a kernel
                if let Some(l) = crate::log::get() {
                    l.console(&out);
                }
                io.last_output = Some(Instant::now());
                io.waiting = false;
                io.watchers.retain_mut(|w| w(&out));
                shared.changed.notify_all();
            }
            match status {
                Status::Exited(c) => break (Some(format!("exited ({c})")), None),
                Status::Fault(f) => break (Some(f), None),
                Status::Idle(wake) => {
                    // Waiting for input: not busy reading files whose contents are still on their
                    // way, nor asleep in the middle of a command (time.sleep)
                    let (waiting, blobs) = {
                        let p = smp.lock();
                        (p.waiting_for_input(), p.waiting_on_blobs())
                    };
                    if !waiting {
                        io.last_ran = Some(Instant::now());
                    } else if !io.waiting {
                        shared.changed.notify_all();
                    }
                    io.waiting = waiting;
                    // Until a deadline, or input. A file's contents on their way (a page touched
                    // for the first time, as the first command after a restore does many times)
                    // come from the site's directory in about a millisecond: look again that soon,
                    // not in 50; a job running is looked at every 10
                    // (Nothing running and a job waiting: its shell's files are on their way)
                    let soon = blobs || running.is_empty() && !queued.is_empty();
                    let most = Duration::from_millis(if soon { 1 } else if running.is_empty() { 50 } else { 10 });
                    let wait = wake.map_or(most, |w| w.saturating_duration_since(Instant::now())).min(most);
                    if io.input.is_empty() && io.resize.is_none() && io.jobs.is_empty() && io.saves.is_empty() && io.compiled.is_empty() && io.restarts.is_empty() {
                        let _ = shared.changed.wait_timeout(io, wait);
                    }
                },
                // Still at work at the end of its turn
                Status::Running => {
                    io.last_ran = Some(Instant::now());
                    io.waiting = false;
                },
            }
        };
        // Every thread back in the process (for a save), and the other CPUs' threads end
        smp.pause(workers);
        smp.stop();
        out
    })
}

/// A restart_app: the site's program started afresh in place of `p` (`fresh`), what it printed as
/// it started going where its output goes. Jobs still running were the old program's: they end.
fn restart(vm: &mut Vm<NativePlatform>, p: &mut Process, shared: &Arc<Shared>, running: &mut Vec<Running>) -> Result<(), String> {
    let (site, ready) = shared.app.clone().ok_or("restart_app: this machine doesn't know its site")?;
    for j in running.drain(..) {
        j.end_with("the app was restarted");
    }
    let (fresh, printed) = fresh(vm, &site, ready.as_deref())?;
    *p = fresh;
    let mut io = shared.io.lock().unwrap();
    if !printed.is_empty() {
        io.output.extend_from_slice(&printed);
        if let Some(l) = crate::log::get() {
            l.console(&printed);
        }
        io.last_output = Some(Instant::now());
        io.waiting = false;
        io.watchers.retain_mut(|w| w(&printed));
    }
    shared.changed.notify_all();
    Ok(())
}

/// Starts the jobs waiting, in the order asked for. One with a disk limit runs alone, since the
/// limit is the whole filesystem's: it waits for those running to end, and those after it for it.
fn start_jobs(p: &mut Process, board: &Arc<armless::Board>, running: &mut Vec<Running>, queued: &mut VecDeque<Asked>) {
    let mut held = VecDeque::new();
    for mut a in queued.drain(..) {
        if job::stopping() {
            let _ = a.answer.send(Err("the instance is stopping".into()));
            continue;
        }
        if a.req.cancel.load(std::sync::atomic::Ordering::SeqCst) {
            let _ = a.answer.send(Ok(job::Done { cancelled: true, ..Default::default() }));
            continue;
        }
        let limited = a.req.limits.disk_mb.is_some();
        let alone = limited || running.iter().any(|j| j.limits.disk_mb.is_some());
        if !held.is_empty() || (alone && !running.is_empty()) {
            held.push_back(a);
            continue;
        }
        let (since, id) = a.tried.get_or_insert_with(|| (Instant::now(), job::token()));
        match start_job(p, board, &a.req, id.clone()) {
            Ok(Some(s)) => {
                let _ = a.started.set(Instant::now());
                if let Some(started) = &a.req.started {
                    started();
                }
                running.push(Running {
                    id: s.id,
                    cancelled: false,
                    pid: s.pid,
                    ws: s.ws,
                    guard: if a.req.instance { crate::limits::Guard::from_now(&a.req.limits) } else { crate::limits::Guard::new(&a.req.limits) },
                    cancel: a.req.cancel.clone(),
                    before: s.before,
                    begun: Instant::now(),
                    deadline: Instant::now() + a.req.timeout,
                    output: Vec::new(),
                    stopping: None,
                    answer: a.answer,
                    limits: a.req.limits.clone(),
                    output_over: false,
                    truncated: false,
                    ending: None,
                    disk: s.disk,
                    dir: Some(s.dir),
                    _beside: s.beside,
                })
            },
            // Its shell's files on their way: asked again next time, for so long
            Ok(None) if since.elapsed() < SHELL_WAIT => held.push_back(a),
            Ok(None) => {
                let _ = a.answer.send(Err("the job's shell: its files didn't arrive".into()));
            },
            Err(e) => {
                let _ = a.answer.send(Err(e));
            },
        }
    }
    *queued = held;
}

/// A job as a process of its own beside the program (`Process::spawn`), a shell running the job's
/// script as a machine with a kernel runs it on its serial shell (`job::scripts`): its files in
/// /sgjob/`id`, the image's environment, its workspace or the home directory. None while the
/// shell's files are on their way.
fn start_job(p: &mut Process, board: &Arc<armless::Board>, req: &job::Request, id: String) -> Result<Option<Started>, String> {
    if req.limits.in_guest() {
        return Err(crate::limits::NO_KERNEL.into());
    }
    let given: u64 = req.files.iter().map(|f| f.1.len() as u64).sum();
    if given > req.limits.copy_bytes() {
        return Err(format!("the job's files are {} MB, more than its copy limit ({} MB)", given >> 20, req.limits.copy_mb));
    }
    let ws = format!("/sgjob/{id}");
    let (_, cmd) = job::scripts_limited(&id, &ws, &req.env, &req.command, req.home, &crate::limits::Limits::default(), req.workdir.as_deref())?;
    // With a workdir, its files go there (no kernel caches what it has seen: written from here,
    // the program sees them at once) and its in/ and out/ are there
    let wd = req.workdir.as_deref().map_or(ws.clone(), |w| w.trim_end_matches('/').to_string());
    let before = if req.workdir.is_some() { job::guest_stamps(board, &format!("{wd}/out")) } else { job::Stamps::new() };
    let dir = job::JobDir(board.clone(), ws.clone());
    for (rel, data, mode) in &req.files {
        // However it is spelled (`/out/x`, `./out/x`), nothing goes in the job's own directories
        let first = rel.split('/').find(|c| !c.is_empty() && *c != ".");
        if matches!(first, Some(".sg" | "out")) || rel.split('/').any(|c| c == "..") {
            continue;
        }
        board.fs_write_file(&format!("{wd}/{rel}"), data, *mode)?;
    }
    board.fs_mkdir(&format!("{wd}/in"))?;
    board.fs_mkdir(&format!("{wd}/out"))?;
    board.fs_write_file(&format!("{ws}/.sg/cmd"), cmd.as_bytes(), 0o755)?;
    // The disk limit counts what the job writes, from here (lifted when it ends)
    let disk = req.limits.disk_mb.and_then(|mb| job::DiskLimit::set(board.clone(), mb));
    let argv = ["/bin/sh".to_string(), format!("{ws}/.sg/cmd")];
    let env = ["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin".to_string(), "HOME=/root".to_string()];
    match p.spawn(&argv, &env, &wd, None) {
        Ok(pid) => {
            p.spawn_close_input(pid);
            crate::log::event(
                "job_start",
                json!({
                    "job": id,
                    "cmd": req.command,
                    // Names only: values can be secrets
                    "env": req.env.iter().map(|(k, _)| k.as_str()).collect::<Vec<_>>(),
                    "files": req.files.len(),
                    "timeout": req.timeout.as_secs_f64(),
                    "workdir": req.workdir,
                    "labels": job::labels_json(&req.labels),
                }),
            );
            Ok(Some(Started { pid, ws: wd, id, before, disk, dir, beside: job::Beside::new() }))
        },
        Err(ExecError::Need(_)) => Ok(None),
        Err(e) => Err(format!("the job's shell: {e}")),
    }
}

/// What a running job printed, its time kept, and its end: true once it has ended and been
/// answered (its out/ files taken back, as a machine with a kernel's job's are).
fn follow_job(p: &mut Process, board: &armless::Board, j: &mut Running) -> bool {
    if j.ending.is_some() {
        return finish_job(board, j);
    }
    let Some(r) = p.spawn_poll(j.pid) else {
        let _ = j.answer.send(Err("the job is gone".into()));
        return true;
    };
    // A job's output in serial.log, where a kernel's job shell writes (its jobs run on ttyS0)
    if let Some(l) = crate::log::get() {
        l.serial(&r.stdout);
        l.serial(&r.stderr);
    }
    j.output.extend(r.stdout);
    j.output.extend(r.stderr);
    let now = Instant::now();
    // Past its output limit: stopped as one out of time is, what it printed cut there
    // (With no limit of its own, no more is kept than what is ever taken back)
    let max = j.limits.output.unwrap_or(job::OUTPUT_CAP);
    if j.output.len() as u64 > max {
        j.output.truncate(max as usize);
        j.truncated = true;
        if j.limits.output.is_some() && !j.output_over && j.stopping.is_none() && r.exit.is_none() {
            p.spawn_kill(j.pid, 15);
            j.stopping = Some(now);
            j.output_over = true;
        }
    }
    // Past this process's memory or CPU time: ended at once (this process ends with it)
    let aborted = j.guard.check();
    if let (Some(a), None) = (aborted, r.exit) {
        p.spawn_kill(j.pid, 9);
        p.spawn_release(j.pid);
        let done = job::Done {
            output: std::mem::take(&mut j.output),
            ms: j.begun.elapsed().as_millis() as u64,
            killed: true,
            oom: a == crate::limits::Abort::Rss,
            cpu_time_exceeded: a == crate::limits::Abort::CpuTime,
            output_truncated: j.truncated,
            ..Default::default()
        };
        crate::log::event("job_end", json!({ "job": j.id, "killed": true, "oom": done.oom, "cpu_time_exceeded": done.cpu_time_exceeded }));
        (j.disk, j.dir) = (None, None);
        let _ = j.answer.send(Ok(done));
        return true;
    }
    // The instance stopping (its max runtime, a stop file, snowglobe stop): the job is stopped
    // as one out of time is, and says it was cancelled
    let cancelled = job::stopping() || j.cancel.load(std::sync::atomic::Ordering::SeqCst);
    if cancelled && j.stopping.is_none() && r.exit.is_none() {
        p.spawn_kill(j.pid, 15);
        j.stopping = Some(now);
        j.cancelled = true;
        return false;
    }
    match (r.exit, j.stopping) {
        (Some(status), stopping) => {
            // Stopped: what it started goes with it, even what ignores TERM (as a kernel's job
            // launcher kills its session). One that ended by itself leaves what it started running
            if stopping.is_some() {
                p.spawn_kill(j.pid, 9);
            }
            p.spawn_release(j.pid);
            let mut done = job::Done {
                output: std::mem::take(&mut j.output),
                ms: j.begun.elapsed().as_millis() as u64,
                ..Default::default()
            };
            done.output_truncated = j.truncated;
            if stopping.is_some() {
                done.timed_out = !j.cancelled && !j.output_over;
                done.cancelled = j.cancelled;
                done.killed = true;
            } else {
                done.status = Some(status);
            }
            j.ending = Some((done, now + job::BLOB_WAIT));
            finish_job(board, j)
        },
        // Out of time: what it started is told to stop, then killed
        (None, None) if now >= j.deadline => {
            p.spawn_kill(j.pid, 15);
            j.stopping = Some(now);
            false
        },
        (None, Some(at)) if now >= at + JOB_KILL_GRACE => {
            p.spawn_kill(j.pid, 9);
            false
        },
        (None, _) => false,
    }
}

/// A job that is over takes what it wrote to out/, however it ended, up to the copy limit, and
/// is answered: true once it is. Not yet (false) while contents of files there are on their way.
fn finish_job(board: &armless::Board, j: &mut Running) -> bool {
    let Some((_, until)) = j.ending else { return false };
    let tree = job::read_guest_tree_since(board, &format!("{}/out", j.ws), j.limits.copy_bytes(), &j.before);
    if !tree.wanted.is_empty() && Instant::now() < until {
        board.want_blobs(&tree.wanted);
        return false;
    }
    let Some((mut done, _)) = j.ending.take() else { return false };
    done.out = tree.files;
    done.out_truncated = tree.cut;
    done.disk_full = board.fs_write_budget().is_some_and(|b| b.hit);
    (j.disk, j.dir) = (None, None);
    let shown = &done.output[..done.output.len().min(64 << 10)];
    crate::log::event(
        "job_end",
        json!({
            "job": j.id,
            "status": done.status,
            "timed_out": done.timed_out,
            "cancelled": done.cancelled,
            "killed": done.killed,
            "output_truncated": done.output_truncated,
            "disk_full": done.disk_full,
            "out_truncated": done.out_truncated,
            "ms": done.ms,
            "output": String::from_utf8_lossy(shown),
            "output_bytes": done.output.len(),
            "out_files": done.out.len(),
        }),
    );
    let _ = j.answer.send(Ok(done));
    true
}

impl Running {
    /// Ended from outside (the program stopped or was restarted): what was over already has its
    /// result, the rest the reason.
    fn end_with(mut self, why: &str) {
        (self.disk, self.dir) = (None, None);
        let answer = match self.ending.take() {
            Some((done, _)) => Ok(done),
            None => Err(why.to_string()),
        };
        let _ = self.answer.send(answer);
    }
}

/// One console client: an exec types its command and a newline, and is answered with what the
/// program printed until it waits for input again; a job runs in a shell of its own beside the
/// program (`start_job`); an attach streams the terminal both ways.
/// A job for the program's thread to run (`drive`): where its answer comes.
pub fn ask_job(shared: &Arc<Shared>, req: job::Request) -> std::sync::mpsc::Receiver<Result<job::Done, String>> {
    let (tx, rx) = std::sync::mpsc::channel();
    shared.io.lock().unwrap().jobs.push(Asked { req, answer: tx, started: Default::default(), tried: None });
    shared.changed.notify_all();
    rx
}

fn serve(shared: &Arc<Shared>, host: &Arc<armless::native::NativeHost>, stream: UnixStream) {
    let Ok(mut writer) = stream.try_clone() else { return };
    let mut reader = BufReader::new(stream);
    let mut header = Vec::new();
    if reader.read_until(b'\n', &mut header).is_err() {
        return;
    }
    let request: serde_json::Value = serde_json::from_slice(&header).unwrap_or(json!({}));
    let mode = request["mode"].as_str().unwrap_or("");
    if mode == "attach" {
        let mut io = shared.io.lock().unwrap();
        if let (Some(rows), Some(cols)) = (request["rows"].as_u64(), request["cols"].as_u64()) {
            io.resize = Some((cols as u16, rows as u16));
        }
        let Ok(mut w) = writer.try_clone() else { return };
        let _ = w.set_write_timeout(Some(Duration::from_secs(5)));
        io.watchers.push(Box::new(move |b| w.write_all(b).is_ok()));
        drop(io);
        let mut buf = [0u8; 4096];
        loop {
            match reader.read(&mut buf) {
                Ok(0) | Err(_) => break,
                Ok(n) => {
                    shared.io.lock().unwrap().input.extend(&buf[..n]);
                    shared.changed.notify_all();
                },
            }
        }
        return;
    }
    match mode {
        // A template's restart_app: the program started afresh, answered once it is ready
        "restart_app" => {
            let (tx, rx) = std::sync::mpsc::channel();
            shared.io.lock().unwrap().restarts.push(tx);
            shared.changed.notify_all();
            let answer = match rx.recv() {
                Ok(Ok(())) => json!({ "restarted": true }),
                Ok(Err(e)) => json!({ "error": e }),
                Err(_) => json!({ "error": "the program stopped" }),
            };
            let _ = writer.write_all(format!("{answer}\n").as_bytes());
            return;
        },
        // The whole machine, and the process, to a file (and its .user beside it), from which a
        // fork server starts a machine again
        "save" => {
            let answer = match request["path"].as_str() {
                Some(path) => {
                    let (tx, rx) = std::sync::mpsc::channel();
                    shared.io.lock().unwrap().saves.push((PathBuf::from(path), tx));
                    shared.changed.notify_all();
                    match rx.recv() {
                        Ok(Ok((bytes, ms))) => json!({ "saved": path, "bytes": bytes, "ms": ms }),
                        Ok(Err(e)) => json!({ "error": e }),
                        Err(_) => json!({ "error": "the program stopped" }),
                    }
                },
                None => json!({ "error": "save: a path" }),
            };
            let _ = writer.write_all(format!("{answer}\n").as_bytes());
            return;
        },
        // Where the guest's connections to other machines go (a fleet's links)
        "links" => {
            let answer = match crate::run::links(&request["links"]) {
                Ok(l) => {
                    let n = l.len();
                    host.set_links(crate::machine::with_gpu_link(l));
                    json!({ "links": n })
                },
                Err(e) => json!({ "error": e }),
            };
            let _ = writer.write_all(format!("{answer}\n").as_bytes());
            return;
        },
        // The daemon's channel for the links' connections (linker.rs), held until it closes
        "linker" => {
            if reader.buffer().is_empty() {
                crate::linker::serve(reader.into_inner());
            }
            return;
        },
        // A connection to a guest port (a service's, a forwarded one's), as for a machine with a
        // kernel: the client waits for this answer before it sends
        "connect" => {
            let Some(port) = request["port"].as_u64().and_then(|p| u16::try_from(p).ok()).filter(|&p| p > 0) else {
                let _ = writer.write_all(format!("{}\n", json!({ "error": "connect: a port" })).as_bytes());
                return;
            };
            if !reader.buffer().is_empty() {
                let _ = writer.write_all(format!("{}\n", json!({ "error": "connect: send nothing before the answer" })).as_bytes());
                return;
            }
            if writer.write_all(format!("{}\n", json!({ "connected": port })).as_bytes()).is_err() {
                return;
            }
            host.forward(std::net::TcpStream::from(std::os::fd::OwnedFd::from(reader.into_inner())), port);
            return;
        },
        _ => {},
    }
    if mode == "job" {
        // A job: a shell of its own beside the program (`start_job`), answered as a machine with
        // a kernel answers one
        let answer = match job::from_json(&request).and_then(|r| crate::limits::for_instance(&r.limits, crate::machine::egress()).map(|_| r)) {
            Err(e) => json!({ "error": e }),
            Ok(mut req) => {
                // A machine's job: killed past its limits (the machine goes on), and when its
                // client goes
                req.instance = true;
                req.started = job::announce(&request, &writer);
                job::watch_cancel(&writer, req.cancel.clone());
                let wait = req.timeout + JOB_KILL_GRACE + Duration::from_secs(30);
                let (tx, rx) = std::sync::mpsc::channel();
                let started = Arc::new(OnceLock::new());
                {
                    let mut io = shared.io.lock().unwrap();
                    io.jobs.push(Asked { req, answer: tx, started: started.clone(), tried: None });
                    shared.changed.notify_all();
                }
                // Its time to end is counted from its start: it may wait its turn
                loop {
                    match rx.recv_timeout(Duration::from_millis(200)) {
                        Ok(Ok(done)) => break job::to_json(&done),
                        Ok(Err(e)) => break json!({ "error": e }),
                        Err(RecvTimeoutError::Timeout) if started.get().is_none_or(|at| at.elapsed() < wait) => {},
                        Err(_) => break json!({ "error": "the job did not end" }),
                    }
                }
            },
        };
        let _ = writer.write_all(format!("{answer}\n").as_bytes());
        return;
    }
    let command = match mode {
        "exec" => request["command"].as_str(),
        _ => {
            let _ = writer.write_all(format!("{}\n", json!({ "error": format!("{mode}: not in user mode") })).as_bytes());
            return;
        },
    }
    .unwrap_or("")
    .to_string();
    let timeout = Duration::from_secs_f64(request["timeout"].as_f64().unwrap_or(300.0));
    let begun = Instant::now();
    let mut io = shared.io.lock().unwrap();
    let mark = io.output.len();
    let prompt = shared.prompt(&io);
    io.input.extend(command.as_bytes());
    io.input.push_back(b'\n');
    io.waiting = false;
    shared.changed.notify_all();
    let output = loop {
        if io.answered(mark, &prompt) {
            break Some(io.output[mark..].to_vec());
        }
        if io.ended.is_some() || begun.elapsed() > timeout {
            break (io.output.len() > mark).then(|| io.output[mark..].to_vec());
        }
        io = shared.changed.wait_timeout(io, Duration::from_millis(50)).unwrap().0;
    };
    drop(io);
    // What the command printed, as with a kernel: without the line's echo and the prompt after it
    let (answer, _) = crate::run::command_output(&shown(&output.unwrap_or_default()), &command, &prompt);
    let _ = writer.write_all(&answer);
}

/// Program output as the screen shows it, in plain text: lines as a terminal leaves them (a REPL
/// redraws the line it reads at every key), no colours or terminal queries.
fn shown(b: &[u8]) -> String {
    String::from_utf8_lossy(&crate::text::plain(&crate::text::rendered(&crate::text::without_queries(b)))).into_owned()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::{self, EMPTY_FS};

    #[test]
    fn a_command_is_answered_once_the_program_waits_and_no_longer_works() {
        let ago = |ms| Instant::now().checked_sub(Duration::from_millis(ms));
        let mut io = Io { output: b"1 + 1\r\n".to_vec(), last_output: ago(5000), waiting: true, ..Io::default() };
        assert!(io.answered(0, "jshell>"), "it waits, and has not worked since");
        assert!(!io.answered(7, "jshell>"), "nothing printed since the command");
        // A thread reads the keys, another works the answer out
        io.last_ran = ago(500);
        assert!(!io.answered(0, "jshell>"));
        assert!(io.answered(0, ""), "a program with no prompt");
        io.waiting = false;
        assert!(!io.answered(0, "jshell>"));
        // Back at its prompt, whatever its other threads do
        io.output.extend(b"$1 ==> 2\r\n\r\njshell> ");
        assert!(io.answered(0, "jshell>"));
        io.last_output = ago(20);
        assert!(!io.answered(0, "jshell>"), "still printing");
    }

    #[test]
    fn the_first_commands_prompt_is_the_one_the_site_was_saved_at() {
        let (_, site) = testing::site("user-prompt", &[("run.json", b"{}"), ("system/console.bin", b"Welcome\r\n\x1b[?2004h\r\njshell> ")]);
        let shared = Shared::for_site(&site);
        let mut io = Io::default();
        assert_eq!(shared.prompt(&io), "jshell>");
        io.output.extend(b"1 + 1\r\n2\r\n   ...> ");
        assert_eq!(shared.prompt(&io), "...>");
    }

    #[test]
    fn a_sites_name_makes_its_hostname() {
        for (name, want) in [
            ("python", "python"),
            ("Python + Rich in the browser", "python-rich-in-the-browser"),
            ("python:3.12-alpine", "python-3-12-alpine"),
            ("ghcr.io/acme/app@sha256:ab", "ghcr-io-acme-app-sha256-ab"),
            ("  --Mixed__CASE--  ", "mixed-case"),
            ("Ünïcödé café", "n-c-d-caf"),
            ("", "snowglobe"),
            ("+++ ---", "snowglobe"),
            ("日本語", "snowglobe"),
        ] {
            assert_eq!(hostname(name), want, "{name:?}");
        }
        // At most a label's 63 bytes, and no dash left at the end by the cut
        let long = hostname(&format!("{}-{}", "a".repeat(62), "b".repeat(10)));
        assert_eq!(long, "a".repeat(62));
        assert_eq!(hostname(&"x".repeat(100)).len(), 63);
    }

    #[test]
    fn a_state_has_been_asleep_since_it_was_saved_and_never_for_less_than_nothing() {
        let now = UNIX_EPOCH + Duration::from_secs(1_800_000_000);
        assert_eq!(asleep(Some(now - Duration::from_secs(3 * 86_400)), now), Duration::from_secs(3 * 86_400));
        assert_eq!(asleep(Some(now), now), Duration::ZERO);
        // Saved "in the future" (another host's clock ahead of this one's): no time
        assert_eq!(asleep(Some(now + Duration::from_secs(60)), now), Duration::ZERO);
        // Not known (a site built before it was recorded): no time
        assert_eq!(asleep(None, now), Duration::ZERO);
        assert_eq!(epoch_ms(UNIX_EPOCH + Duration::from_millis(1_789_000_000_123)), 1_789_000_000_123);
        assert_eq!(epoch_ms(UNIX_EPOCH - Duration::from_secs(1)), 0);
    }

    #[test]
    fn a_sites_state_was_saved_when_its_run_json_says() {
        let (_, site) = testing::site("user-saved-at", &[("run.json", br#"{"title":"t","saved_at_ms":1789000000123}"#)]);
        assert_eq!(site_saved_at(&site), Some(UNIX_EPOCH + Duration::from_millis(1_789_000_000_123)));
        // Built before it was recorded
        let (_, old) = testing::site("user-saved-at-old", &[("run.json", br#"{"title":"t"}"#)]);
        assert_eq!(site_saved_at(&old), None);
    }

    /// A static aarch64 Linux program: it writes its hostname (uname's nodename, 65 bytes), sleeps
    /// 1000 s (nanosleep) and exits 0.
    fn sleeper() -> Vec<u8> {
        elf(&[
            0xD10803FF, // sub sp, sp, #0x200
            0x910003E0, // mov x0, sp
            0xD2801408, // mov x8, #160 (uname)
            0xD4000001, // svc #0
            0xD2800020, // mov x0, #1
            0x910107E1, // add x1, sp, #65 (nodename)
            0xD2800822, // mov x2, #65
            0xD2800808, // mov x8, #64 (write)
            0xD4000001, // svc #0
            0xD2807D03, // mov x3, #1000
            0xF90083E3, // str x3, [sp, #0x100] (tv_sec)
            0xF90087FF, // str xzr, [sp, #0x108] (tv_nsec)
            0x910403E0, // add x0, sp, #0x100
            0xD2800001, // mov x1, #0
            0xD2800CA8, // mov x8, #101 (nanosleep)
            0xD4000001, // svc #0
            0xD2800000, // mov x0, #0
            0xD2800BC8, // mov x8, #94 (exit_group)
            0xD4000001, // svc #0
        ])
    }

    /// A static aarch64 Linux executable of `code` alone.
    fn elf(code: &[u32]) -> Vec<u8> {
        let (base, headers) = (0x40_0000u64, 64 + 56);
        let size = (headers + code.len() * 4) as u64;
        let mut elf = Vec::new();
        elf.extend_from_slice(&[0x7f, b'E', b'L', b'F', 2, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0]);
        elf.extend_from_slice(&2u16.to_le_bytes()); // ET_EXEC
        elf.extend_from_slice(&183u16.to_le_bytes()); // EM_AARCH64
        elf.extend_from_slice(&1u32.to_le_bytes());
        elf.extend_from_slice(&(base + headers as u64).to_le_bytes()); // entry
        elf.extend_from_slice(&64u64.to_le_bytes()); // phoff
        elf.extend_from_slice(&0u64.to_le_bytes()); // shoff
        elf.extend_from_slice(&0u32.to_le_bytes()); // flags
        for h in [64u16, 56, 1, 64, 0, 0] {
            elf.extend_from_slice(&h.to_le_bytes()); // ehsize, phentsize, phnum, shentsize, shnum, shstrndx
        }
        elf.extend_from_slice(&1u32.to_le_bytes()); // PT_LOAD
        elf.extend_from_slice(&5u32.to_le_bytes()); // R X
        for v in [0, base, base, size, size, 0x1000] {
            elf.extend_from_slice(&v.to_le_bytes()); // offset, vaddr, paddr, filesz, memsz, align
        }
        for i in code {
            elf.extend_from_slice(&i.to_le_bytes());
        }
        elf
    }

    /// As `sleeper`, without the sleep: writes 65 bytes and exits 0.
    fn writer() -> Vec<u8> {
        elf(&[
            0xD10803FF, 0x910003E0, 0xD2801408, 0xD4000001, // uname into the stack
            0xD2800020, 0x910107E1, 0xD2800822, 0xD2800808, 0xD4000001, // write its nodename
            0xD2800000, 0xD2800BC8, 0xD4000001, // exit_group(0)
        ])
    }

    /// Jobs beside a program asleep, their shell (/bin/sh) `shell`, followed as `drive` does.
    struct Jobs {
        vm: Vm<NativePlatform>,
        p: Process,
        running: Vec<Running>,
        queued: VecDeque<Asked>,
    }

    type Answer = std::sync::mpsc::Receiver<Result<job::Done, String>>;

    impl Jobs {
        fn new(name: &str, shell: &[u8]) -> Jobs {
            let (_, site) = testing::site(name, &[("system/filesystem.json", EMPTY_FS)]);
            let spec = Spec { memory_mb: 64, cpus: 1, network: "none".into(), gpu: false, free_page_reporting: false };
            let (mut vm, _clock) = machine::new_vm_jit(&spec, &site, false).unwrap();
            vm.board.fs_write_file("/sleeper", &sleeper(), 0o755).unwrap();
            vm.board.fs_write_file("/bin/sh", shell, 0o755).unwrap();
            let opts = ExecOptions { std: StdStreams::Terminal, hostname: Some("jobs".into()) };
            let p = Process::exec_with(&mut vm.cpus[0], vm.board.clone(), &["/sleeper".to_string()], &[], "/", &opts).unwrap();
            Jobs { vm, p, running: Vec::new(), queued: VecDeque::new() }
        }

        fn ask(&mut self, timeout: Duration, limits: crate::limits::Limits) -> (Answer, Arc<std::sync::atomic::AtomicBool>) {
            let (tx, rx) = std::sync::mpsc::channel();
            let req = job::Request { command: "x".into(), timeout, limits, ..Default::default() };
            let cancel = req.cancel.clone();
            self.queued.push_back(Asked { req, answer: tx, started: Default::default(), tried: None });
            (rx, cancel)
        }

        fn run_until(&mut self, mut done: impl FnMut(&[Running], &armless::Board) -> bool) {
            let board = self.vm.board.clone();
            let smp = Smp::new(&mut self.p);
            let begun = Instant::now();
            loop {
                {
                    let mut p = smp.lock();
                    start_jobs(&mut p, &board, &mut self.running, &mut self.queued);
                    self.running.retain_mut(|j| !follow_job(&mut p, &board, j));
                }
                if done(&self.running, &board) {
                    return;
                }
                assert!(begun.elapsed() < Duration::from_secs(20), "{} running, {} waiting", self.running.len(), self.queued.len());
                smp.poke();
                if let Status::Idle(_) = smp.run(0, &mut self.vm.cpus[0], Duration::from_millis(5)) {
                    std::thread::sleep(Duration::from_millis(2));
                }
            }
        }
    }

    fn disk(mb: u64) -> crate::limits::Limits {
        crate::limits::Limits { disk_mb: Some(mb), ..Default::default() }
    }

    fn budget(board: &armless::Board) -> Option<u64> {
        board.fs_write_budget().map(|b| b.limit >> 20)
    }

    #[test]
    fn a_job_with_a_disk_limit_runs_alone() {
        let mut jobs = Jobs::new("user-disk-alone", &sleeper());
        let short = Duration::from_millis(300);
        let answers = [
            jobs.ask(short, Default::default()).0,
            jobs.ask(short, disk(1)).0,
            jobs.ask(short, disk(2)).0,
            jobs.ask(short, Default::default()).0,
        ];
        // Each in the order asked: how many run beside it, and the limit set then
        let mut seen: Vec<(String, usize, Option<u64>)> = Vec::new();
        jobs.run_until(|running, board| {
            for j in running {
                if !seen.iter().any(|s| s.0 == j.id) {
                    seen.push((j.id.clone(), running.len(), budget(board)));
                }
            }
            running.is_empty() && seen.len() == 4
        });
        let seen: Vec<_> = seen.into_iter().map(|(_, beside, limit)| (beside, limit)).collect();
        assert_eq!(seen, [(1, None), (1, Some(1)), (1, Some(2)), (1, None)]);
        assert_eq!(budget(&jobs.vm.board), None);
        for a in answers {
            assert!(a.try_recv().unwrap().unwrap().timed_out);
        }
    }

    #[test]
    fn a_job_waiting_for_its_shell_has_one_directory() {
        let mut jobs = Jobs::new("user-shell-coming", &sleeper());
        // A shell whose contents nothing brings
        let fs = br#"{"fsroot":[["bin",0,0,16877,0,0,[["sh",100,0,33261,0,0,"0123456789.bin.zst"]]]],"version":3,"size":100}"#;
        let (_, site) = testing::site("user-shell-coming-site", &[("system/filesystem.json", fs)]);
        let spec = Spec { memory_mb: 64, cpus: 1, network: "none".into(), gpu: false, free_page_reporting: false };
        let (vm, _clock) = machine::new_vm_jit(&spec, &site, false).unwrap();
        vm.board.fs_write_file("/sleeper", &sleeper(), 0o755).unwrap();
        jobs.vm = vm;
        let opts = ExecOptions { std: StdStreams::Terminal, hostname: Some("jobs".into()) };
        jobs.p = Process::exec_with(&mut jobs.vm.cpus[0], jobs.vm.board.clone(), &["/sleeper".to_string()], &[], "/", &opts).unwrap();
        let (_answer, _) = jobs.ask(Duration::from_secs(1), Default::default());
        let board = jobs.vm.board.clone();
        for _ in 0..5 {
            start_jobs(&mut jobs.p, &board, &mut jobs.running, &mut jobs.queued);
        }
        assert_eq!((jobs.running.len(), jobs.queued.len()), (0, 1), "still waiting for its shell");
        let dirs = board
            .with_fs(|f| f.lookup_path("/sgjob").and_then(|d| f.list(d).ok()).map(|l| l.iter().filter(|e| e.0 != b"." && e.0 != b"..").count()));
        assert_eq!(dirs.unwrap(), Some(1));
    }

    #[test]
    fn a_job_waiting_for_its_turn_whose_client_goes_never_starts() {
        let mut jobs = Jobs::new("user-queued-cancel", &sleeper());
        let (first, _) = jobs.ask(Duration::from_millis(500), Default::default());
        let (second, cancel) = jobs.ask(Duration::from_secs(30), disk(1));
        jobs.run_until(|running, _| running.len() == 1);
        cancel.store(true, std::sync::atomic::Ordering::SeqCst);
        let mut answered = None;
        jobs.run_until(|running, _| {
            answered = answered.take().or_else(|| second.try_recv().ok());
            running.is_empty()
        });
        assert!(answered.unwrap().unwrap().cancelled);
        assert!(first.try_recv().unwrap().unwrap().timed_out);
    }

    #[test]
    fn a_job_waiting_for_its_turn_says_when_it_comes() {
        let mut jobs = Jobs::new("user-queued-turn", &sleeper());
        let (_first, first_gone) = jobs.ask(Duration::from_secs(30), Default::default());
        let (_second, second_gone) = jobs.ask(Duration::from_secs(30), disk(1));
        let (tx, turn) = std::sync::mpsc::channel();
        jobs.queued[1].req.started = Some(Box::new(move || tx.send(()).unwrap()));
        jobs.run_until(|running, _| running.len() == 1);
        assert!(turn.try_recv().is_err(), "said before its turn");
        first_gone.store(true, std::sync::atomic::Ordering::SeqCst);
        let mut said = false;
        jobs.run_until(|_, _| {
            said = said || turn.try_recv().is_ok();
            said
        });
        second_gone.store(true, std::sync::atomic::Ordering::SeqCst);
        jobs.run_until(|running, _| running.is_empty());
        assert!(turn.try_recv().is_err(), "said once");
    }

    #[test]
    fn a_job_ended_by_a_restart_lifts_its_disk_limit_and_empties_its_directory() {
        let mut jobs = Jobs::new("user-restart-job", &sleeper());
        let (answer, _) = jobs.ask(Duration::from_secs(30), disk(1));
        jobs.run_until(|running, _| running.len() == 1);
        let j = jobs.running.pop().unwrap();
        let cmd = format!("/sgjob/{}/.sg/cmd", j.id);
        assert!(!job::read_guest(&jobs.vm.board, &cmd, None).0.is_empty());
        assert_eq!(budget(&jobs.vm.board), Some(1));
        assert_eq!(job::BESIDE_HERE.get(), 1);
        j.end_with("the app was restarted");
        // wait_idle no longer waits for it
        assert_eq!(job::BESIDE_HERE.get(), 0);
        assert_eq!(answer.try_recv().unwrap().err().unwrap(), "the app was restarted");
        assert_eq!(budget(&jobs.vm.board), None);
        assert_eq!(job::read_guest(&jobs.vm.board, &cmd, None).0, b"");
    }

    #[test]
    fn output_cut_at_its_limit_is_said_to_be_however_the_job_ends() {
        let mut jobs = Jobs::new("user-truncated", &writer());
        let limits = crate::limits::Limits { output: Some(3), ..Default::default() };
        let (answer, _) = jobs.ask(Duration::from_secs(30), limits);
        let mut answered = None;
        jobs.run_until(|_, _| {
            answered = answered.take().or_else(|| answer.try_recv().ok());
            answered.is_some()
        });
        let done = answered.unwrap().unwrap();
        assert_eq!(done.output.len(), 3);
        assert!(done.output_truncated);
    }

    /// The program on CPU 0 until it ends or for `most`: how it is then, and what it printed.
    fn run_for(vm: &mut Vm<NativePlatform>, p: &mut Process, most: Duration) -> (Status, Vec<u8>) {
        let smp = Smp::new(p);
        let begun = Instant::now();
        let mut out = Vec::new();
        loop {
            let status = smp.run(0, &mut vm.cpus[0], Duration::from_millis(20));
            out.extend(smp.lock().take_output());
            if matches!(status, Status::Exited(_) | Status::Fault(_)) || begun.elapsed() >= most {
                return (status, out);
            }
            if let Status::Idle(_) = status {
                std::thread::sleep(Duration::from_millis(5));
            }
        }
    }

    /// The program as a site's is started (its hostname the site's) and saved as `snapshot save`
    /// saves it; restored from that save, it reaps orphans, and its clocks go on by the time it was
    /// saved for: its sleep, 1000 s off at the save, is over once it was saved an hour before.
    #[test]
    fn a_saved_program_is_restored_with_its_hostname_reaping_and_the_time_it_was_saved_for() {
        let (root, site) = testing::site("user-restore", &[("system/filesystem.json", EMPTY_FS)]);
        let spec = Spec { memory_mb: 32, cpus: 1, network: "none".into(), gpu: false, free_page_reporting: false };
        let (mut vm, _clock) = machine::new_vm_jit(&spec, &site, false).unwrap();
        vm.board.fs_write_file("/sleeper", &sleeper(), 0o755).unwrap();
        let opts = ExecOptions { std: StdStreams::Terminal, hostname: Some(hostname("My Site!")) };
        let mut p = Process::exec_with(&mut vm.cpus[0], vm.board.clone(), &["/sleeper".to_string()], &[], "/", &opts).unwrap();
        let (status, out) = run_for(&mut vm, &mut p, Duration::from_millis(500));
        assert!(matches!(status, Status::Idle(_)), "asleep: {status:?}");
        assert_eq!(String::from_utf8_lossy(&out).trim_end_matches('\0'), "my-site");

        let path = root.join("saved");
        save_machine(&mut vm, &mut p, &path).unwrap();
        let restore_at = |ago: Duration| {
            let user = std::fs::File::options().write(true).open(user_path(&path)).unwrap();
            user.set_modified(SystemTime::now() - ago).unwrap();
            restore(&site, &spec, None, Some(Saved::read(&path).unwrap()), false).unwrap()
        };

        // Saved a moment ago: still asleep
        let (mut vm, mut p, asleep) = restore_at(Duration::ZERO);
        assert!(asleep < Duration::from_secs(5), "{asleep:?}");
        assert!(p.reap_orphans, "a restored program reaps orphans, as pid 1 of a container does");
        let (status, _) = run_for(&mut vm, &mut p, Duration::from_millis(500));
        assert!(matches!(status, Status::Idle(Some(_))), "still asleep: {status:?}");

        // Saved an hour ago: its sleep is over at once
        let (mut vm, mut p, asleep) = restore_at(Duration::from_secs(3600));
        assert!(asleep >= Duration::from_secs(3600) && asleep < Duration::from_secs(3660), "{asleep:?}");
        let (status, _) = run_for(&mut vm, &mut p, Duration::from_secs(10));
        assert!(matches!(status, Status::Exited(0)), "woke and ended: {status:?}");
    }
}
