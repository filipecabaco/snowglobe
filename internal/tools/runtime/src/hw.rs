//! A kernel's CPUs in hardware: armless's `hypervisor` feature, Hypervisor.framework on Apple
//! silicon and KVM on Linux arm64. A site booted, snapshotted and run this way runs 10-20 times
//! faster than under the JIT, and its snapshot carries the host's counter frequency (24 MHz on
//! Apple silicon), which the JIT and the browser restore as well.
//!
//! On by default; `ARMLESS_HV=0` keeps the CPUs emulated, and `ARMLESS_HV=1` says why when they
//! can't go in hardware (otherwise they quietly stay with the JIT: an unsigned build, a container
//! without `/dev/kvm`, an x86_64 host). Only for a kernel: a site with no kernel has its system
//! calls answered by armless, and stays emulated.
//!
//! Only where armless's own GIC works in hardware (`hypervisor_probe`): that's every Mac, but not
//! KVM under some nested hypervisors, where a machine would need KVM's GICv3, which can't be saved,
//! and which no snapshot made elsewhere has.
//!
//! On Linux, `run` and `serve` confine themselves (Landlock) before the machine is made: their
//! policies let it reach /dev/kvm (`allow_kvm`).
//!
//! One VM per process: the first machine that asks has it. `--serve` forks after its restore, so
//! there each job enables it in the child (`enable_runner`), as it does the JIT.

use armless::platform::NativePlatform;
use armless::runner::{NativeCpu, Runner};
use armless::vm::Vm;

/// ARMLESS_HV as the process started with it (`take_env`).
static ASKED: std::sync::OnceLock<Option<bool>> = std::sync::OnceLock::new();

fn parse(v: Option<&str>) -> Option<bool> {
    match v {
        Some("0") | Some("off") => Some(false),
        Some("1") | Some("on") => Some(true),
        _ => None,
    }
}

/// Read ARMLESS_HV and take it out of the environment, first thing, before any thread: armless's
/// runner would act on it too, for every machine (one with no kernel, `--serve`'s before its
/// fork), and this module decides instead.
pub fn take_env() {
    let v = std::env::var("ARMLESS_HV").ok();
    let _ = ASKED.set(parse(v.as_deref()));
    std::env::remove_var("ARMLESS_HV");
}

/// What ARMLESS_HV asks: `Some(false)` off, `Some(true)` on and loud, `None` on and quiet.
fn asked() -> Option<bool> {
    *ASKED.get_or_init(|| parse(std::env::var("ARMLESS_HV").ok().as_deref()))
}

/// Whether this host can run armless's machines in hardware.
#[cfg(all(feature = "hypervisor", target_arch = "aarch64", any(target_os = "macos", target_os = "linux")))]
fn usable() -> Result<(), String> {
    static PROBE: std::sync::OnceLock<Result<bool, String>> = std::sync::OnceLock::new();
    match PROBE.get_or_init(armless::cpu::hypervisor_probe) {
        Ok(false) => Ok(()),
        Ok(true) => Err("this hypervisor doesn't deliver armless's GIC (a nested KVM?)".into()),
        Err(e) => Err(e.clone()),
    }
}

#[cfg(not(all(feature = "hypervisor", target_arch = "aarch64", any(target_os = "macos", target_os = "linux"))))]
fn usable() -> Result<(), String> {
    Err("this snowglobe-vm has no hypervisor support (Apple silicon or Linux arm64, with --features hypervisor)".into())
}

/// Put every CPU in hardware, or none: the first that can't stops it.
fn enable(cpus: usize, mut each: impl FnMut(usize, &mut dyn FnMut(&mut NativeCpu) -> Result<(), String>) -> Result<(), String>) -> bool {
    let loud = match asked() {
        Some(false) => return false,
        Some(true) => true,
        None => false,
    };
    let all = usable().and_then(|()| (0..cpus).try_for_each(|i| each(i, &mut |c: &mut NativeCpu| hw_one(c))));
    match all {
        Ok(()) => true,
        Err(e) => {
            if loud {
                eprintln!("snowglobe-vm: {e}; not running in hardware");
            } else if e.contains("com.apple.security.hypervisor") {
                // A build of its own, not signed (a release is): ten times slower than it could be
                eprintln!("snowglobe-vm: not signed for Hypervisor.framework, so running emulated: sign it with internal/tools/runtime/sign-macos.sh (or `mise run vm`)");
            }
            false
        },
    }
}

#[cfg(all(feature = "hypervisor", target_arch = "aarch64", any(target_os = "macos", target_os = "linux")))]
fn hw_one(c: &mut NativeCpu) -> Result<(), String> {
    c.enable_hypervisor()
}

#[cfg(not(all(feature = "hypervisor", target_arch = "aarch64", any(target_os = "macos", target_os = "linux"))))]
fn hw_one(_: &mut NativeCpu) -> Result<(), String> {
    Err("no hypervisor support".into())
}

/// Lets `policy` open /dev/kvm and drive it (Landlock grants a device in `write` its ioctls), for
/// a site with a kernel, on Linux, unless ARMLESS_HV=0: `run` and `serve` confine themselves
/// before their machine is made.
pub fn allow_kvm(policy: &mut crate::sandbox::Policy, site: &crate::site::Site) {
    let kvm = std::path::Path::new("/dev/kvm");
    if cfg!(all(feature = "hypervisor", target_os = "linux", target_arch = "aarch64"))
        && asked() != Some(false)
        && !crate::user::is_user(site)
        && kvm.exists()
    {
        policy.write.push(kvm.to_path_buf());
    }
}

/// A machine not running yet, a kernel's: its CPUs in hardware if they can be. Says whether.
pub fn enable_vm(vm: &mut Vm<NativePlatform>) -> bool {
    let cpus = &mut vm.cpus;
    let n = cpus.len();
    enable(n, |i, f| f(&mut cpus[i]))
}

/// The generic timer's frequency on Apple silicon (every M-series chip): what an emulated build's
/// machine counts at, so that its snapshot runs in hardware on a Mac (snapshot.rs).
pub const APPLE_COUNTER_HZ: u64 = 24_000_000;

/// `snowglobe-vm hw-check`: whether a machine made here runs in hardware (a small one, made and
/// dropped), so snowglobe can choose to run sites natively. Says why not (ARMLESS_HV=0 included).
pub fn check() -> Result<String, String> {
    if asked() == Some(false) {
        return Err("ARMLESS_HV=0".into());
    }
    usable()?;
    let config = armless::vm::Config { memory_size: 16 << 20, cpus: 1, ..Default::default() };
    let (mut vm, _clock) = armless::runner::new_vm_on(config, None)?;
    let n = vm.cpus.len();
    let cpus = &mut vm.cpus;
    (0..n).try_for_each(|i| hw_one(&mut cpus[i]))?;
    Ok("this host runs a kernel's CPUs in hardware".into())
}

/// `enable_vm` for a machine already in a runner (a `--serve` job, after the fork).
pub fn enable_runner(runner: &Runner, cpus: usize) -> bool {
    enable(cpus, |i, f| runner.with_cpu(i, |c| f(c)))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn armless_hv_0_keeps_the_cpus_emulated() {
        assert_eq!(parse(Some("0")), Some(false));
        assert_eq!(parse(Some("off")), Some(false));
        assert_eq!(parse(Some("1")), Some(true));
        assert_eq!(parse(None), None);
        assert_eq!(parse(Some("yes please")), None);
    }
}
