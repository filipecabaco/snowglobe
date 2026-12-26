//! The machine a site runs on, and what it is doing (for "is it quiet yet?").

use std::collections::HashSet;
use std::sync::{Arc, Condvar, Mutex};
use std::time::{Duration, Instant};

use armless::dev::{DeviceConfig, Event};
use armless::native::{Egress, HostOptions, NativeHost, Tunnel};

use crate::limits::Egress as Egress_;
use armless::platform::{Clock, NativePlatform};
use armless::vm::{Config, Vm};

use crate::site::Site;

/// The guest's kernel command line: the root filesystem is the 9p device.
pub const CMDLINE: &str = "rw root=host9p rootfstype=9p rootflags=trans=virtio,cache=loose \
                           modules=virtio_pci console=ttyS0 init_on_free=on";

/// The command line a site boots with. Without `memory_cgroup` (`snapshot --memory-cgroup`,
/// `snowglobe build --memory-limits`) the kernel's memory controller is off: every page the
/// guest allocates or frees is then not accounted to a cgroup, which costs a fork-heavy job ~5%
/// in the emulator, and a job asking for `memory_limit_mb` there fails saying so. The CPU and
/// pids controllers cost nothing measurable and are always there.
///
/// A site built for limits also expedites RCU grace periods: the first move of a process into a
/// cgroup after a restore (every limited job's) waits for one, ~6 ms in the emulator, ~0.5 ms
/// expedited on its one CPU. It costs other jobs ~1.5 ms (results-exclave-2026-11.md), which a
/// site whose jobs take no memory limit needn't pay.
pub fn cmdline(memory_cgroup: bool) -> String {
    if memory_cgroup {
        format!("{CMDLINE} rcupdate.rcu_expedited=1")
    } else {
        format!("{CMDLINE} cgroup_disable=memory")
    }
}

/// Everything here must match between the snapshot and every restore of it.
#[derive(Clone)]
pub struct Spec {
    pub memory_mb: usize,
    pub cpus: usize,
    /// "none" or "fetch": the site's network, what the sandbox and egress go by
    pub network: String,
    /// The site was built with --gpu (run.json's `gpu`): the guest has a network device for the
    /// GPU's link even with no network, its egress denied (`device`, `host`)
    pub gpu: bool,
    /// A virtio-balloon through which the guest's kernel reports the memory it freed, which is
    /// zeroed so a snapshot leaves it out (run.json's `free_page_reporting`: sites built before
    /// it have no such device, and their snapshots restore only without one)
    pub free_page_reporting: bool,
}

impl Spec {
    /// Whether the guest has a network device: for its network, or for the GPU's link alone (as
    /// the snapshot was taken, `tools.SnapshotArgs`).
    pub fn device(&self) -> bool {
        self.network == "fetch" || self.gpu
    }
}

pub fn new_vm(spec: &Spec, site: &Site) -> Result<(Vm<NativePlatform>, Arc<Clock>), String> {
    new_vm_jit(spec, site, true)
}

/// The JIT for this run, once `choose_jit` decided it.
static JIT: std::sync::OnceLock<bool> = std::sync::OnceLock::new();

/// Decide whether a run of a site compiles hot guest code to host code (the native JIT) or keeps
/// the interpreter, which is slower and smaller: `--jit on|off` for this run, else the host's
/// ARMLESS_JIT, else the site's own choice (run.json's `jit`, from `snowglobe build --jit` or the
/// label snowglobe.jit), else on. `jit_wanted` says it from then on.
pub fn choose_jit(info: &serde_json::Value, flag: Option<&str>) -> Result<bool, String> {
    let on = decide_jit(info, flag, std::env::var("ARMLESS_JIT").ok().as_deref())?;
    let _ = JIT.set(on);
    Ok(on)
}

/// `choose_jit`'s choice, from the site's run.json, the run's --jit and the host's ARMLESS_JIT.
fn decide_jit(info: &serde_json::Value, flag: Option<&str>, env: Option<&str>) -> Result<bool, String> {
    Ok(match (flag, env) {
        (Some("on"), _) => true,
        (Some("off"), _) => false,
        (Some(v), _) => return Err(format!("--jit {v}: on or off")),
        (None, Some(v)) => v != "off",
        (None, None) => info["jit"].as_bool().unwrap_or(true),
    })
}

/// Whether the JIT is on: as `choose_jit` decided for a run, or (a build, which doesn't decide)
/// unless ARMLESS_JIT=off.
pub fn jit_wanted() -> bool {
    match JIT.get() {
        Some(&on) => on,
        None => std::env::var("ARMLESS_JIT").map_or(true, |v| v != "off"),
    }
}

/// `new_vm`, with the JIT left off when `jit` is false: its compiler threads would not survive a
/// fork (`serve` turns it on in each child, `enable_jit`).
pub fn new_vm_jit(spec: &Spec, site: &Site, jit: bool) -> Result<(Vm<NativePlatform>, Arc<Clock>), String> {
    new_vm_on(spec, site, jit, None)
}

/// `new_vm_jit`, on `ram` when there is one (the snapshot's image, `image::open`).
pub fn new_vm_on(spec: &Spec, site: &Site, jit: bool, ram: Option<armless::Ram>) -> Result<(Vm<NativePlatform>, Arc<Clock>), String> {
    let config = Config {
        memory_size: (spec.memory_mb as u64) << 20,
        cpus: spec.cpus,
        devices: DeviceConfig {
            console: true,
            fs_tag: Some("host9p".into()),
            net: spec.device(),
            free_page_reporting: spec.free_page_reporting,
            ..Default::default()
        },
    };
    let (mut vm, clock) = armless::runner::new_vm_on(config, ram)?;
    // Hot guest code is compiled to host code (armless's native JIT): booting, exercising and
    // running a site spend most of their time in emulated code. ARMLESS_JIT=off keeps the
    // interpreter; where the host can't run generated code the CPU stays interpreted anyway.
    if jit && jit_wanted() {
        for cpu in vm.cpus.iter_mut().filter(|c| !c.jit.enabled) {
            cpu.enable_native_jit();
        }
    }
    if let Some(e) = crate::extender::of(site) {
        vm.extend(&[e]);
    }
    vm.board.load_filesystem(&site.need("system/filesystem.json")?)?;
    // With a network, the guest's HTTPS ends in the machine's web relay, with certificates from
    // the CA made for this site (which the guest trusts); its requests then go out from here. A
    // device for the GPU alone was snapshotted with the relay too (none of it goes out)
    if spec.device() {
        vm.board.set_tls(&site.need("system/tls.json")?)?;
    }
    Ok((vm, clock))
}

/// The console's output so far (the last MiB of it) and offsets into the whole stream.
#[derive(Default)]
pub struct Screen {
    pub buf: Vec<u8>,
    /// Bytes dropped from the front of `buf`
    pub dropped: usize,
}

impl Screen {
    pub fn total(&self) -> usize {
        self.dropped + self.buf.len()
    }
    /// Everything printed since stream offset `from`.
    pub fn since(&self, from: usize) -> &[u8] {
        &self.buf[from.saturating_sub(self.dropped).min(self.buf.len())..]
    }
}

type Watcher = Box<dyn FnMut(&[u8]) -> bool + Send>;

/// What the machine has been doing, as seen from its events.
pub struct Activity {
    pub screen: Mutex<Screen>,
    pub screen_cv: Condvar,
    pub serial: Mutex<Vec<u8>>,
    /// Bytes dropped from the front of `serial` (it keeps the last few MiB)
    serial_dropped: std::sync::atomic::AtomicUsize,
    pub last: Mutex<Instant>,
    /// When the console last printed (None: never)
    pub last_console: Mutex<Option<Instant>>,
    /// TCP connections open between the guest and the outside
    connections: Mutex<HashSet<u32>>,
    /// Tunnelled destinations: their connections (a database pool, a LISTEN) stay open while
    /// the app idles, so only their traffic counts as activity
    tunnels: Mutex<Vec<Tunnel>>,
    /// Files fetched in the current phase, when recording, in the order first fetched
    pub reads: Mutex<Option<Reads>>,
    watchers: Mutex<Vec<Watcher>>,
    pub echo_serial: bool,
    /// The serial shell may still be running a job that never ended (`job`)
    pub shell_busy: std::sync::atomic::AtomicBool,
}

const SCREEN_MAX: usize = 1 << 20;

/// The files a phase fetched, each once, in the order the guest first fetched them: the order a
/// warm pack built from them streams in.
#[derive(Default, Debug, Clone, PartialEq)]
pub struct Reads {
    order: Vec<String>,
    seen: HashSet<String>,
}

impl Reads {
    pub fn new() -> Reads {
        Reads::default()
    }

    /// Note a file read; false if it was already.
    pub fn insert(&mut self, name: String) -> bool {
        if self.seen.contains(&name) {
            return false;
        }
        self.seen.insert(name.clone());
        self.order.push(name);
        true
    }

    pub fn len(&self) -> usize {
        self.order.len()
    }

    pub fn is_empty(&self) -> bool {
        self.order.is_empty()
    }

    pub fn iter(&self) -> std::slice::Iter<'_, String> {
        self.order.iter()
    }

    pub fn into_vec(self) -> Vec<String> {
        self.order
    }
}

impl Extend<String> for Reads {
    fn extend<I: IntoIterator<Item = String>>(&mut self, names: I) {
        for n in names {
            self.insert(n);
        }
    }
}

impl<'a> IntoIterator for &'a Reads {
    type Item = &'a String;
    type IntoIter = std::slice::Iter<'a, String>;
    fn into_iter(self) -> Self::IntoIter {
        self.order.iter()
    }
}

impl Activity {
    pub fn new(echo_serial: bool) -> Arc<Activity> {
        Arc::new(Activity {
            screen: Mutex::default(),
            screen_cv: Condvar::new(),
            serial: Mutex::default(),
            serial_dropped: Default::default(),
            last: Mutex::new(Instant::now()),
            last_console: Mutex::new(None),
            connections: Mutex::default(),
            tunnels: Mutex::default(),
            reads: Mutex::new(None),
            watchers: Mutex::default(),
            echo_serial,
            shell_busy: Default::default(),
        })
    }

    /// Whether the guest has TCP connections open.
    pub fn connected(&self) -> bool {
        !self.connections.lock().unwrap().is_empty()
    }

    pub fn touch(&self) {
        *self.last.lock().unwrap() = Instant::now();
    }

    pub fn idle_for(&self) -> Duration {
        self.last.lock().unwrap().elapsed()
    }

    /// Called with every console chunk until it returns false.
    pub fn watch(&self, w: Watcher) {
        self.watchers.lock().unwrap().push(w);
    }

    /// Drop the watchers that are done now (each is called with nothing printed), rather than at
    /// the next console output.
    pub fn unwatch_done(&self) {
        self.watchers.lock().unwrap().retain_mut(|w| w(&[]));
    }

    pub fn observe(self: &Arc<Self>, e: &Event) {
        match e {
            Event::Console(b) => {
                {
                    let mut s = self.screen.lock().unwrap();
                    s.buf.extend_from_slice(b);
                    if s.buf.len() > SCREEN_MAX * 2 {
                        let cut = s.buf.len() - SCREEN_MAX;
                        s.buf.drain(..cut);
                        s.dropped += cut;
                    }
                }
                self.screen_cv.notify_all();
                self.touch();
                *self.last_console.lock().unwrap() = Some(Instant::now());
                if let Some(l) = crate::log::get() {
                    l.console(b);
                }
                self.watchers.lock().unwrap().retain_mut(|w| w(b));
            },
            Event::Serial(b) => {
                if let Some(l) = crate::log::get() {
                    l.serial(b);
                }
                if self.echo_serial {
                    use std::io::Write;
                    let mut out = std::io::stdout();
                    let _ = out.write_all(b);
                    let _ = out.flush();
                }
                {
                    let mut s = self.serial.lock().unwrap();
                    s.extend_from_slice(b);
                    if s.len() > SCREEN_MAX * 4 {
                        let cut = s.len() - SCREEN_MAX * 2;
                        s.drain(..cut);
                        self.serial_dropped.fetch_add(cut, std::sync::atomic::Ordering::SeqCst);
                    }
                }
                self.screen_cv.notify_all();
            },
            Event::Blob(name) => {
                if let Some(r) = self.reads.lock().unwrap().as_mut() {
                    r.insert(name.clone());
                }
                self.touch();
            },
            Event::TcpOpen { host, port, .. }
                if self.tunnels.lock().unwrap().iter().any(|t| t.matches(host, *port)) =>
            {
                self.touch()
            },
            Event::TcpOpen { id, .. }
            | Event::TcpConnected { id }
            | Event::HttpRequest { id, .. }
            | Event::WsOpen { id, .. } => {
                self.connections.lock().unwrap().insert(*id);
                self.touch();
            },
            Event::TcpClosed { id } => {
                self.connections.lock().unwrap().remove(id);
                self.touch();
            },
            Event::TcpData { .. } | Event::TcpEof { .. } | Event::WsMessage { .. } | Event::WsClose { .. } => {
                self.touch()
            },
        }
    }

    /// Offset of the serial output's end, in the whole stream.
    pub fn serial_total(&self) -> usize {
        let s = self.serial.lock().unwrap();
        self.serial_dropped.load(std::sync::atomic::Ordering::SeqCst) + s.len()
    }

    /// The serial output since stream offset `from`.
    pub fn serial_since(&self, from: usize) -> Vec<u8> {
        let s = self.serial.lock().unwrap();
        let dropped = self.serial_dropped.load(std::sync::atomic::Ordering::SeqCst);
        s[from.saturating_sub(dropped).min(s.len())..].to_vec()
    }

    /// Wait until `test` passes on the serial output (or the timeout).
    pub fn wait_serial(&self, timeout: Duration, test: impl Fn(&[u8]) -> bool) -> bool {
        let deadline = Instant::now() + timeout;
        let mut s = self.screen.lock().unwrap();
        loop {
            if test(&self.serial.lock().unwrap()) {
                return true;
            }
            let left = deadline.saturating_duration_since(Instant::now());
            if left.is_zero() {
                return false;
            }
            s = self.screen_cv.wait_timeout(s, left.min(Duration::from_millis(200))).unwrap().0;
        }
    }
}

/// Where the guest's TCP goes besides straight out: host-side, so not part of the snapshot.
#[derive(Default)]
pub struct Net {
    /// Destinations carried over WebSockets, as in the page
    pub tunnels: Vec<Tunnel>,
    /// Loopback and private addresses are off limits unless allowed
    pub allow_private: bool,
    /// Nothing leaves at all but links (`--egress none`)
    pub deny_all: bool,
    /// Only these TCP ports are reached (empty: any): `--egress https` is 443
    pub ports: Vec<u16>,
}

/// This process's machine's egress (`host` sets it): what every job on its control socket has
static EGRESS: std::sync::atomic::AtomicU8 = std::sync::atomic::AtomicU8::new(Egress_::None as u8);

/// How far this process's machine reaches (none until its host side has started, or without a
/// network)
pub fn egress() -> Egress_ {
    match EGRESS.load(std::sync::atomic::Ordering::SeqCst) {
        x if x == Egress_::Https as u8 => Egress_::Https,
        x if x == Egress_::Internet as u8 => Egress_::Internet,
        x if x == Egress_::Private as u8 => Egress_::Private,
        _ => Egress_::None,
    }
}

/// Refuses a tunnel whose URL has a user or password before its host (`user:token@host`): the
/// request is made of the host, port and path alone, and a URL with more is one no connection is
/// made to. Said at the start, without repeating them.
fn no_credentials(spec: &str) -> Result<(), String> {
    let Some((_, rest)) = spec.split_once("://") else { return Ok(()) };
    let authority = rest.split(['/', '?', '#']).next().unwrap_or_default();
    match authority.rsplit_once('@') {
        Some((_, host)) => Err(format!(
            "the URL for {host} has a user or password (user:password@host), which can't be used: \
             put the token in its path or query if the server takes it there"
        )),
        None => Ok(()),
    }
}

impl Net {
    /// `--tunnel [HOST:]PORT=URL` (repeatable), `--egress` and `--allow-private`; without --tunnel, the
    /// ones the site was built with (run.json's `tunnels`), if any.
    pub fn from_args(args: &crate::Args, saved: Option<&serde_json::Value>) -> Result<Net, String> {
        let specs = args.all("tunnel");
        let tunnels: Vec<Tunnel> = if !specs.is_empty() {
            specs
                .iter()
                .map(|s| {
                    no_credentials(s).map_err(|e| format!("--tunnel: {e}"))?;
                    Tunnel::parse(s).ok_or_else(|| format!("--tunnel {s}: use [HOST:]PORT=ws://..., wss://... or tcp://HOST:PORT"))
                })
                .collect::<Result<_, _>>()?
        } else {
            saved
                .and_then(|v| v.as_array())
                .into_iter()
                .flatten()
                .map(|t| {
                    Some(Tunnel {
                        host: t["host"].as_str().map(str::to_string),
                        port: u16::try_from(t["port"].as_u64()?).ok()?,
                        url: t["url"].as_str()?.to_string(),
                    })
                })
                .collect::<Option<_>>()
                .ok_or("run.json: tunnels must be { host, port, url }")?
        };
        for t in &tunnels {
            no_credentials(&t.url).map_err(|e| format!("run.json: {e}"))?;
        }
        // --egress none | https | internet | private (--allow-private is private)
        let egress = match args.get("egress") {
            None | Some("internet") if args.has("allow-private") => Egress_::Private,
            None => Egress_::Internet,
            Some(e) => Egress_::parse(e).map_err(|e| format!("--{e}"))?,
        };
        Ok(Net { tunnels, ..Net::default() }.with_egress(egress))
    }

    /// How far the guest's TCP reaches (`limits::Egress`)
    pub fn egress(&self) -> Egress_ {
        if self.deny_all {
            Egress_::None
        } else if self.allow_private {
            Egress_::Private
        } else if self.ports == [443] {
            Egress_::Https
        } else {
            Egress_::Internet
        }
    }

    fn with_egress(self, e: Egress_) -> Net {
        Net {
            deny_all: e == Egress_::None,
            allow_private: e == Egress_::Private,
            ports: if e == Egress_::Https { vec![443] } else { Vec::new() },
            ..self
        }
    }

    /// A job's own egress, no more than this one's (what a serving process was started with is
    /// the most any of its jobs gets).
    pub fn narrowed(self, e: Option<Egress_>) -> Result<Net, String> {
        let Some(e) = e else { return Ok(self) };
        let most = self.egress();
        if e > most {
            return Err(format!("egress {}: this server allows at most {} (its --egress)", e.name(), most.name()));
        }
        Ok(self.with_egress(e))
    }
}

/// The host side of the machine: the site's blobs, the network if the site has one.
pub fn host(board: &Arc<armless::Board>, site: &Site, network: &str, net: Net, activity: &Arc<Activity>) -> NativeHost {
    *activity.tunnels.lock().unwrap() = net.tunnels.clone();
    // A site with the GPU and no network: its device is for the GPU's link alone
    let net = if gpu_only(site) { net.with_egress(Egress_::None) } else { net };
    let e = if network == "fetch" { net.egress() } else { Egress_::None };
    EGRESS.store(e as u8, std::sync::atomic::Ordering::SeqCst);
    let a = activity.clone();
    let host = NativeHost::spawn(
        board.clone(),
        HostOptions {
            blobs: None,
            blob_source: Some(site.blobs()),
            // For the network, or for the GPU's link alone (egress none, above)
            network: network == "fetch" || site_gpu(site),
            // Direct, or through the proxy the environment names: sandboxes that only let HTTPS
            // out through a (TLS-intercepting) proxy work too
            egress: Egress { allow_private: net.allow_private, deny_all: net.deny_all, ports: net.ports, ..Egress::from_env() },
            tunnels: net.tunnels,
        },
        Box::new(move |e| a.observe(e)),
    );
    // A daemon's links: opened by the daemon over its channel, as a confined machine connects
    // to no Unix socket itself. The GPU's (a site built with --gpu) is answered here
    let gpu = site_gpu(site);
    GPU_ON.store(gpu, std::sync::atomic::Ordering::SeqCst);
    let budget = gpu_memory_mb(site);
    let daemon = crate::linker::dialer();
    host.set_link_dialer(Arc::new(move |t: &armless::native::Tunnel| {
        if gpu && is_gpu_link(t) {
            return Some(gpu::connect(budget));
        }
        daemon(t)
    }));
    if gpu {
        host.set_links(vec![gpu_link()]);
    }
    host
}

/// Whether this run's site was built with --gpu (run.json's `gpu`), as `host` found.
static GPU_ON: std::sync::atomic::AtomicBool = std::sync::atomic::AtomicBool::new(false);

/// A site built with --gpu and no network (run.json `"network": "none", "gpu": true`).
fn gpu_only(site: &Site) -> bool {
    site.file("run.json")
        .and_then(|b| serde_json::from_slice::<serde_json::Value>(&b[..]).ok())
        .is_some_and(|v| v["gpu"].as_bool() == Some(true) && v["network"].as_str().unwrap_or("none") == "none")
}

/// The GPU memory the site's guest may take, in MB (run.json's `gpu_memory_mb`, from
/// --gpu-memory); `None`: armless-gpu's default (or ARMLESS_GPU_MEMORY_MB).
pub fn gpu_memory_mb(site: &Site) -> Option<u64> {
    site.file("run.json")
        .and_then(|b| serde_json::from_slice::<serde_json::Value>(&b[..]).ok())
        .and_then(|v| v["gpu_memory_mb"].as_u64())
        .filter(|&mb| mb > 0)
}

pub fn site_gpu(site: &Site) -> bool {
    site.file("run.json")
        .and_then(|b| serde_json::from_slice::<serde_json::Value>(&b[..]).ok())
        .is_some_and(|v| v["gpu"].as_bool() == Some(true))
}

/// The guest's way to the host's GPU: gpu.internal:7070, a link the dialer answers in-process
/// (the unix:// address is a placeholder; nothing is connected to).
fn gpu_link() -> armless::native::Tunnel {
    armless::native::Tunnel { host: Some("gpu.internal".into()), port: 7070, url: "unix:///snowglobe-gpu".into() }
}

fn is_gpu_link(t: &armless::native::Tunnel) -> bool {
    t.port == 7070 && t.host.as_deref() == Some("gpu.internal")
}

/// For a site built with --gpu: finds the host's GPU (before the sandbox), and says what the
/// sandbox must still let the driver reach (`gpu_paths`). Whether there is a GPU.
pub fn open_gpu(site: &Site) -> bool {
    gpu::open(gpu_memory_mb(site))
}

/// What a GPU driver reads and opens after the device is found: the loader's and drivers'
/// configuration and libraries, the devices' descriptions in /sys, and the device nodes (opened
/// read-write). Read paths, then written ones; those not on this system are left out.
pub fn gpu_paths() -> (Vec<std::path::PathBuf>, Vec<std::path::PathBuf>) {
    let read = ["/usr/share/vulkan", "/etc/vulkan", "/usr/local/share/vulkan", "/usr/share/glvnd", "/usr/share/drirc.d",
        "/etc/drirc", "/usr/lib", "/usr/lib64", "/lib", "/lib64", "/sys/devices", "/sys/bus/pci", "/sys/class/drm",
        "/proc/self"];
    let write = ["/dev/dri", "/dev/nvidiactl", "/dev/nvidia0", "/dev/nvidia-uvm", "/dev/nvidia-modeset"];
    let keep = |l: &[&str]| l.iter().map(std::path::PathBuf::from).filter(|p| p.exists()).collect::<Vec<_>>();
    (keep(&read), keep(&write))
}

/// For a site built with --gpu: lets `policy` reach what the GPU's driver opens (`gpu_paths`).
pub fn allow_gpu(policy: &mut crate::sandbox::Policy, site: &Site) {
    if site_gpu(site) {
        let (read, write) = gpu_paths();
        policy.read.extend(read);
        policy.write.extend(write);
    }
}

/// A daemon's links, and the GPU's when the site has one: what `set_links` is given.
pub fn with_gpu_link(mut links: Vec<armless::native::Tunnel>) -> Vec<armless::native::Tunnel> {
    if GPU_ON.load(std::sync::atomic::Ordering::SeqCst) && !links.iter().any(is_gpu_link) {
        links.push(gpu_link());
    }
    links
}

#[cfg(feature = "gpu")]
mod gpu {
    use std::sync::{Arc, OnceLock};

    /// The host's GPU, found at the guest's first connection (None: wgpu found no adapter).
    static GPU: OnceLock<Option<Arc<armless_gpu::server::Gpu>>> = OnceLock::new();

    /// The GPU, its guest limited to `memory_mb` of buffers if given.
    fn find(memory_mb: Option<u64>) -> Option<Arc<armless_gpu::server::Gpu>> {
        let gpu = armless_gpu::server::Gpu::new()?;
        Some(Arc::new(match memory_mb {
            Some(mb) => {
                let limits = armless_gpu::server::Limits { memory: mb << 20, ..armless_gpu::server::Limits::from_env() };
                gpu.with_limits(limits)
            },
            None => gpu,
        }))
    }

    /// Finds the GPU now: before the sandbox, while the driver's files can still be read. Whether
    /// there is one.
    pub fn open(memory_mb: Option<u64>) -> bool {
        GPU.get_or_init(|| find(memory_mb)).is_some()
    }

    pub fn connect(memory_mb: Option<u64>) -> std::io::Result<std::net::TcpStream> {
        match GPU.get_or_init(|| find(memory_mb)) {
            Some(g) => armless_gpu::server::connect(g.clone()),
            None => Err(std::io::Error::new(std::io::ErrorKind::NotFound, "no GPU adapter on this host")),
        }
    }
}

#[cfg(not(feature = "gpu"))]
mod gpu {
    pub fn open(_: Option<u64>) -> bool {
        false
    }

    pub fn connect(_: Option<u64>) -> std::io::Result<std::net::TcpStream> {
        Err(std::io::Error::new(std::io::ErrorKind::Unsupported, "this snowglobe-vm was built without the gpu feature"))
    }
}

/// Whether the guest's CPUs are working: a command that computes without printing is not done
/// yet. Judged by the instructions run since the last look; an idle Linux guest runs only its
/// timer ticks (well under a million a second), a busy CPU runs tens of millions.
pub struct Load {
    last: u64,
    at: Instant,
}

/// Instructions per second, over all CPUs, above which the guest counts as busy
const BUSY_RATE: f64 = 25_000_000.0;

impl Load {
    pub fn new(runner: &armless::runner::Runner) -> Load {
        Load { last: runner.insn_count(), at: Instant::now() }
    }

    /// Busy since the last call?
    pub fn busy(&mut self, runner: &armless::runner::Runner) -> bool {
        let now = runner.insn_count();
        let secs = self.at.elapsed().as_secs_f64().max(1e-3);
        let rate = now.saturating_sub(self.last) as f64 / secs;
        self.last = now;
        self.at = Instant::now();
        rate > BUSY_RATE
    }
}

/// Turn the JIT on for every CPU of a machine not running yet (after `new_vm_jit(.., false)`).
pub fn enable_jit(runner: &armless::runner::Runner, cpus: usize) {
    if jit_wanted() {
        for i in 0..cpus {
            // On already (a serving parent compiled before forking): compiling moves to a thread
            runner.with_cpu(i, |c| {
                c.enable_native_jit();
            });
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::{self, site, EMPTY_FS};

    #[test]
    fn a_site_built_for_limits_boots_with_the_memory_controller() {
        assert!(cmdline(false).ends_with(" cgroup_disable=memory") && cmdline(false).starts_with(CMDLINE));
        let limits = cmdline(true);
        assert!(limits.starts_with(CMDLINE) && !limits.contains("cgroup_disable") && limits.contains("rcupdate.rcu_expedited=1"), "{limits}");
    }

    #[test]
    fn the_jit_is_the_runs_choice_then_the_hosts_then_the_sites() {
        let on = serde_json::json!({ "jit": true });
        let off = serde_json::json!({ "jit": false });
        let old = serde_json::json!({});
        assert!(decide_jit(&old, None, None).unwrap(), "a site built before the setting");
        assert!(!decide_jit(&off, None, None).unwrap());
        assert!(decide_jit(&on, None, None).unwrap());
        assert!(!decide_jit(&on, None, Some("off")).unwrap(), "the host's ARMLESS_JIT over the site's");
        assert!(decide_jit(&off, None, Some("1")).unwrap());
        assert!(decide_jit(&off, Some("on"), Some("off")).unwrap(), "the run's --jit over both");
        assert!(!decide_jit(&on, Some("off"), None).unwrap());
        assert!(decide_jit(&on, Some("maybe"), None).is_err());
        // A flag with its value, not a switch and a stray positional
        assert_eq!(args(&["site", "--jit", "off"]).get("jit"), Some("off"));
    }

    fn args(v: &[&str]) -> crate::Args {
        let v: Vec<String> = v.iter().map(|s| s.to_string()).collect();
        crate::Args::parse(&v, crate::RUN_FLAGS).unwrap()
    }

    fn console(a: &Arc<Activity>, b: &[u8]) {
        a.observe(&Event::Console(b.to_vec()));
    }

    fn serial(a: &Arc<Activity>, b: &[u8]) {
        a.observe(&Event::Serial(b.to_vec()));
    }

    #[test]
    fn the_screen_keeps_the_last_of_the_console_and_counts_what_it_dropped() {
        let a = Activity::new(false);
        assert!(a.last_console.lock().unwrap().is_none());
        console(&a, b"hello ");
        console(&a, b"world");
        assert!(a.last_console.lock().unwrap().is_some());
        {
            let s = a.screen.lock().unwrap();
            assert_eq!(s.total(), 11);
            assert_eq!(s.since(6), b"world");
            assert_eq!(s.since(0), b"hello world");
            assert_eq!(s.since(99), b"");
        }
        // Past twice the limit, it is cut back to the last MiB
        console(&a, &vec![b'x'; SCREEN_MAX * 2]);
        let s = a.screen.lock().unwrap();
        assert_eq!(s.buf.len(), SCREEN_MAX);
        assert_eq!(s.total(), 11 + SCREEN_MAX * 2);
        assert_eq!(s.dropped, 11 + SCREEN_MAX);
        // An offset in what was dropped gives everything kept
        assert_eq!(s.since(3).len(), SCREEN_MAX);
        assert_eq!(s.since(s.total() - 2), b"xx");
    }

    #[test]
    fn watchers_see_the_console_until_they_say_stop() {
        let a = Activity::new(false);
        let seen = Arc::new(Mutex::new(Vec::new()));
        let s = seen.clone();
        a.watch(Box::new(move |b| {
            s.lock().unwrap().extend_from_slice(b);
            !b.contains(&b'!')
        }));
        console(&a, b"one ");
        console(&a, b"two!");
        console(&a, b"three");
        serial(&a, b"not the console");
        assert_eq!(*seen.lock().unwrap(), b"one two!");
        // One that is done goes without waiting for output
        let gone = Arc::new(Mutex::new(false));
        let g = gone.clone();
        a.watch(Box::new(move |_| !*g.lock().unwrap()));
        a.unwatch_done();
        assert_eq!(a.watchers.lock().unwrap().len(), 1);
        *gone.lock().unwrap() = true;
        a.unwatch_done();
        assert!(a.watchers.lock().unwrap().is_empty());
    }

    #[test]
    fn the_serial_line_is_kept_apart_with_offsets_into_it() {
        let a = Activity::new(false);
        let before = Instant::now();
        std::thread::sleep(Duration::from_millis(5));
        serial(&a, b"boot\n");
        assert_eq!(a.serial_total(), 5);
        serial(&a, b"# ");
        assert_eq!(a.serial_since(5), b"# ");
        assert_eq!(a.serial_since(100), b"");
        assert!(a.screen.lock().unwrap().buf.is_empty());
        // Serial output is not activity of the app's
        assert!(*a.last.lock().unwrap() < before + Duration::from_millis(5));
        // Past four MiB it keeps the last two
        serial(&a, &vec![b'x'; SCREEN_MAX * 4]);
        assert_eq!(a.serial.lock().unwrap().len(), SCREEN_MAX * 2);
        assert_eq!(a.serial_total(), 7 + SCREEN_MAX * 4);
        assert_eq!(a.serial_since(0).len(), SCREEN_MAX * 2);
        assert_eq!(a.serial_since(a.serial_total() - 1), b"x");
    }

    #[test]
    fn waiting_on_the_serial_line_ends_when_it_shows_or_in_time() {
        let a = Activity::new(false);
        serial(&a, b"login: ");
        assert!(a.wait_serial(Duration::ZERO, |s| s.ends_with(b"login: ")));
        let begun = Instant::now();
        assert!(!a.wait_serial(Duration::from_millis(50), |s| s.ends_with(b"# ")));
        assert!(begun.elapsed() >= Duration::from_millis(50));
        // Woken by the output it waits for, long before its timeout
        let b = a.clone();
        let t = std::thread::spawn(move || {
            std::thread::sleep(Duration::from_millis(30));
            serial(&b, b"\n# ");
        });
        let begun = Instant::now();
        assert!(a.wait_serial(Duration::from_secs(10), |s| s.ends_with(b"# ")));
        assert!(begun.elapsed() < Duration::from_secs(5));
        t.join().unwrap();
    }

    #[test]
    fn files_fetched_are_recorded_only_when_asked() {
        let a = Activity::new(false);
        a.observe(&Event::Blob("before".into()));
        *a.reads.lock().unwrap() = Some(Reads::new());
        a.observe(&Event::Blob("b".into()));
        a.observe(&Event::Blob("a".into()));
        a.observe(&Event::Blob("b".into()));
        // Each once, in the order first fetched
        let reads: Vec<String> = a.reads.lock().unwrap().iter().flatten().cloned().collect();
        assert_eq!(reads, ["b", "a"]);
    }

    #[test]
    fn open_connections_keep_the_guest_busy_until_they_close() {
        let a = Activity::new(false);
        assert!(!a.connected());
        a.observe(&Event::TcpOpen { id: 1, host: "example.com".into(), port: 443 });
        a.observe(&Event::HttpRequest { id: 2, method: "GET".into(), url: "/".into(), headers: vec![], body: vec![] });
        a.observe(&Event::WsOpen { id: 3, url: "wss://x".into(), protocols: vec![] });
        a.observe(&Event::TcpConnected { id: 4 });
        for id in [1, 2, 3] {
            a.observe(&Event::TcpClosed { id });
            assert!(a.connected(), "{id}");
        }
        a.observe(&Event::TcpClosed { id: 4 });
        assert!(!a.connected());
        // Closing what was never open is no matter
        a.observe(&Event::TcpClosed { id: 9 });
        assert!(!a.connected());
    }

    #[test]
    fn a_tunnelled_connection_is_activity_but_not_an_open_connection() {
        let a = Activity::new(false);
        *a.tunnels.lock().unwrap() = vec![Tunnel { host: Some("db".into()), port: 5432, url: "wss://x".into() }];
        a.observe(&Event::TcpOpen { id: 1, host: "DB".into(), port: 5432 });
        assert!(!a.connected(), "a pool that stays open isn't a command still running");
        // Another port of the same host is an ordinary connection
        a.observe(&Event::TcpOpen { id: 2, host: "db".into(), port: 5433 });
        assert!(a.connected());
    }

    #[test]
    fn any_traffic_is_activity() {
        let a = Activity::new(false);
        let quiet = |a: &Arc<Activity>| {
            *a.last.lock().unwrap() = Instant::now() - Duration::from_secs(60);
            assert!(a.idle_for() >= Duration::from_secs(60));
        };
        for e in [
            Event::Console(b"x".to_vec()),
            Event::Blob("b".into()),
            Event::TcpOpen { id: 1, host: "h".into(), port: 1 },
            Event::TcpConnected { id: 1 },
            Event::TcpData { id: 1, data: vec![1] },
            Event::TcpEof { id: 1 },
            Event::WsMessage { id: 1, text: true, data: vec![] },
            Event::WsClose { id: 1, code: 1000 },
            Event::TcpClosed { id: 1 },
        ] {
            quiet(&a);
            a.observe(&e);
            assert!(a.idle_for() < Duration::from_secs(1), "{e:?}");
        }
        quiet(&a);
        a.touch();
        assert!(a.idle_for() < Duration::from_secs(1));
    }

    #[test]
    fn egress_is_none_internet_or_private() {
        let n = Net::from_args(&args(&["--egress", "none"]), None).unwrap();
        assert!(n.deny_all && !n.allow_private);
        let n = Net::from_args(&args(&["--egress", "private"]), None).unwrap();
        assert!(!n.deny_all && n.allow_private);
        let n = Net::from_args(&args(&["--allow-private"]), None).unwrap();
        assert!(!n.deny_all && n.allow_private);
        assert!(!Net::from_args(&args(&[]), None).unwrap().deny_all);
        assert!(Net::from_args(&args(&["--egress", "sometimes"]), None).is_err());
        let n = Net::from_args(&args(&["--egress", "internet", "--allow-private"]), None).unwrap();
        assert_eq!(n.egress(), Egress_::Private);
    }

    #[test]
    fn egress_https_is_port_443_to_public_addresses_only() {
        let n = Net::from_args(&args(&["--egress", "https"]), None).unwrap();
        assert!(!n.deny_all && !n.allow_private);
        assert_eq!(n.ports, [443]);
        assert_eq!(n.egress(), Egress_::Https);
        assert!(Net::from_args(&args(&[]), None).unwrap().ports.is_empty());
    }

    #[test]
    fn a_jobs_egress_is_at_most_its_servers() {
        let server = || Net::from_args(&args(&[]), None).unwrap();
        assert_eq!(server().egress(), Egress_::Internet);
        assert_eq!(server().narrowed(None).unwrap().egress(), Egress_::Internet);
        for e in [Egress_::None, Egress_::Https, Egress_::Internet] {
            assert_eq!(server().narrowed(Some(e)).unwrap().egress(), e);
        }
        let e = server().narrowed(Some(Egress_::Private)).err().unwrap();
        assert_eq!(e, "egress private: this server allows at most internet (its --egress)");
        let none = Net::from_args(&args(&["--egress", "none"]), None).unwrap();
        assert!(none.narrowed(Some(Egress_::Https)).is_err());
        let private = Net::from_args(&args(&["--egress", "private"]), None).unwrap();
        assert_eq!(private.narrowed(Some(Egress_::Https)).unwrap().ports, [443]);
    }

    #[test]
    fn tunnels_come_from_the_flags_else_from_run_json() {

        let saved = serde_json::json!([{ "host": "db", "port": 5432, "url": "wss://a/db" }, { "port": 6379, "url": "ws://b" }]);
        let n = Net::from_args(&args(&[]), Some(&saved)).unwrap();
        assert_eq!(n.tunnels.len(), 2);
        assert_eq!(n.tunnels[0].host.as_deref(), Some("db"));
        assert_eq!((n.tunnels[1].host.as_deref(), n.tunnels[1].port), (None, 6379));
        assert!(!n.allow_private);
        // --tunnel replaces the saved ones
        let n = Net::from_args(&args(&["--tunnel", "cache:1=wss://c", "--allow-private"]), Some(&saved)).unwrap();
        assert_eq!(n.tunnels.len(), 1);
        assert_eq!((n.tunnels[0].port, n.tunnels[0].url.as_str()), (1, "wss://c"));
        assert!(n.allow_private);
        // None saved (or null, as a site without tunnels has)
        assert!(Net::from_args(&args(&[]), None).unwrap().tunnels.is_empty());
        assert!(Net::from_args(&args(&[]), Some(&serde_json::Value::Null)).unwrap().tunnels.is_empty());
    }

    #[test]
    fn bad_tunnels_are_refused() {
        for bad in ["5432", "5432=https://x", ":5432=wss://x", "db:0=wss://x"] {
            let e = Net::from_args(&args(&["--tunnel", bad]), None).err().unwrap();
            assert!(e.starts_with(&format!("--tunnel {bad}:")), "{e}");
        }
        for saved in [
            serde_json::json!([{ "port": 70000, "url": "wss://x" }]),
            serde_json::json!([{ "port": 1 }]),
            serde_json::json!([{ "host": "h", "url": "wss://x" }]),
        ] {
            assert!(Net::from_args(&args(&[]), Some(&saved)).is_err(), "{saved}");
        }
    }

    #[test]
    fn a_tunnel_with_a_user_or_password_in_its_url_is_refused_without_saying_them() {
        use armless::native::egress::Target;
        // Why: the request is made of the URL's host, port and path alone, and no connection to
        // one with more
        assert!(Target::parse("wss://me:s3cret@proxy.example/db").is_none());
        assert!(armless::native::Egress::default().connect("me:s3cret@proxy.example", 80).is_err());
        for url in ["wss://me:s3cret@proxy.example/db", "ws://s3cret@proxy.example", "tcp://me:s3cret@db:5432"] {
            let e = Net::from_args(&args(&["--tunnel", &format!("5432={url}")]), None).err().unwrap();
            assert!(e.starts_with("--tunnel: ") && e.contains("user or password"), "{e}");
            assert!(!e.contains("s3cret"), "{e}");
            let saved = serde_json::json!([{ "port": 5432, "url": url }]);
            let e = Net::from_args(&args(&[]), Some(&saved)).err().unwrap();
            assert!(e.starts_with("run.json: ") && !e.contains("s3cret"), "{e}");
        }
        // An @ past the host is the server's business
        assert!(Net::from_args(&args(&["--tunnel", "1=wss://proxy.example/db?user=me@corp"]), None).is_ok());
    }

    #[test]
    fn a_machine_is_made_from_the_sites_filesystem() {
        let (board, runner) = testing::machine("machine-new");
        board.fs_write_file("/a/b", b"hi", 0o644).unwrap();
        assert_eq!(board.fs_read_tree("/a").unwrap(), Some(vec![("b".to_string(), b"hi".to_vec())]));
        // A machine that never ran is not busy
        let mut load = Load::new(&runner);
        assert!(!load.busy(&runner));
    }

    #[test]
    fn a_machine_needs_its_filesystem_and_with_a_network_its_certificates() {
        let spec = |network: &str| Spec { memory_mb: 16, cpus: 1, network: network.into(), gpu: false, free_page_reporting: false };
        let (_, bare) = site("machine-bare", &[]);
        assert_eq!(new_vm_jit(&spec("none"), &bare, false).err().unwrap(), "system/filesystem.json: not in the site");
        let (_, s) = site("machine-net", &[("system/filesystem.json", EMPTY_FS)]);
        assert_eq!(new_vm_jit(&spec("fetch"), &s, false).err().unwrap(), "system/tls.json: not in the site");
        assert!(new_vm_jit(&Spec { memory_mb: 1, ..spec("none") }, &s, false).is_err());
    }
}
