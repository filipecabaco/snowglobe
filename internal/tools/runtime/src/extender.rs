//! Extenders (armless's `extender`): files that know a program's code from earlier runs of it, so
//! the JIT compiles its pages whole. They know code by its contents, so one learned on any site
//! serves every other with the same build of the program: a kernel, a libc, a language's runtime.
//!
//! `snapshot --extender NAME` puts them in the site as one, system/extenders.bin, which the page
//! and every run load; `learn` makes one of what built sites, and their runs here, compiled.

use std::path::Path;

use armless::extender::Extender;
use armless::jit::profile::Page;

use crate::profile::Learned;
use crate::site::Site;
use crate::Args;

const FILE: &str = "extenders.bin";

/// Merge the extenders `names` (files in the site's system directory) into the site's.
pub fn install(system: &Path, names: &[String]) -> Result<(), String> {
    if names.is_empty() {
        return Ok(());
    }
    let mut all = Extender::default();
    for name in names {
        let e = read(&system.join(name))?;
        all.name = [all.name.as_str(), e.name.as_str()].into_iter().filter(|n| !n.is_empty()).collect::<Vec<_>>().join(", ");
        all.merge(&e);
    }
    std::fs::write(system.join(FILE), all.write()).map_err(|e| format!("{FILE}: {e}"))?;
    eprintln!("Extenders: {} ({} pages of code)", all.name, all.code.len());
    Ok(())
}

/// The site's extenders. One that can't be read is only a warning: a hint, that runs do without.
pub fn of(site: &Site) -> Option<Extender> {
    Extender::read(&site.file(&format!("system/{FILE}"))?)
        .map_err(|e| eprintln!("snowglobe-vm: system/{FILE}: {e}"))
        .ok()
}

/// `learn --out FILE [--name NAME] SITE|EXTENDER...`: add to the extender FILE (made if there is none)
/// what the builds of the sites compiled (and, with a kernel, what their runs on this machine did
/// since), and what other extenders know.
pub fn learn(args: &Args) -> Result<u8, String> {
    let out = Path::new(args.get("out").ok_or("learn needs --out FILE")?);
    if args.positional.is_empty() {
        return Err("learn takes built sites and extenders".into());
    }
    let mut all = if out.exists() { read(out)? } else { Extender::default() };
    if let Some(name) = args.get("name") {
        all.name = name.to_string();
    } else if all.name.is_empty() {
        all.name = out.file_stem().unwrap_or_default().to_string_lossy().into_owned();
    }
    for from in &args.positional {
        let system = Path::new(from).join("system");
        if system.is_dir() {
            all.merge(&Extender::from_profile("", &Learned::open(&Site::system(&system)).prewarm()));
        } else {
            all.merge(&read(Path::new(from))?);
        }
    }
    if all.code.is_empty() {
        return Err("nothing was compiled to learn from".into());
    }
    std::fs::write(out, all.write()).map_err(|e| format!("{}: {e}", out.display()))?;
    println!("{}: {} ({} pages of code)", out.display(), all.name, all.code.len());
    Ok(0)
}

/// `run --learn FILE`: add what a run's CPUs compiled (`pages`) to the extender FILE. The run's
/// result stands whether or not this works.
pub fn add(file: &Path, pages: &[Page]) {
    let known = if file.exists() { read(file) } else { Ok(Extender::default()) };
    let added = known.and_then(|mut e| {
        e.merge(&Extender::from_profile("", pages));
        std::fs::write(file, e.write()).map_err(|e| format!("{}: {e}", file.display()))
    });
    if let Err(e) = added {
        eprintln!("snowglobe-vm: --learn: {e}");
    }
}

fn read(path: &Path) -> Result<Extender, String> {
    let data = std::fs::read(path).map_err(|e| format!("{}: {e}", path.display()))?;
    Extender::read(&data).map_err(|e| format!("{}: {e}", path.display()))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::{site, tmp};
    use armless::jit::profile;

    fn profile_of(hash: u64, entries: &[u16]) -> Vec<Page> {
        vec![Page { key: 0x4000, hash, runs: 1, entries: entries.to_vec() }]
    }

    fn extender(name: &str, hash: u64, entries: &[u16]) -> Vec<u8> {
        Extender::from_profile(name, &profile_of(hash, entries)).write()
    }

    #[test]
    fn a_sites_extenders_are_merged_into_one_file_and_read_back() {
        let (root, s) = site("ext-install", &[("system/a.in", &extender("musl", 1, &[4])), ("system/b.in", &extender("python", 1, &[0]))]);
        assert!(of(&s).is_none(), "none installed yet");
        install(&root.join("system"), &["a.in".into(), "b.in".into()]).unwrap();
        let e = of(&s).unwrap();
        assert_eq!((e.name.as_str(), e.code[&1].as_slice()), ("musl, python", [0, 4].as_slice()));
    }

    #[test]
    fn a_build_refuses_what_is_not_an_extender_and_a_run_does_without_it() {
        let (root, s) = site("ext-bad", &[("system/a.in", b"<html>"), ("system/extenders.bin", b"<html>")]);
        let err = install(&root.join("system"), &["a.in".into()]).unwrap_err();
        assert!(err.contains("a.in: not an extender"), "{err}");
        assert!(of(&s).is_none());
    }

    #[test]
    fn learning_adds_what_sites_compiled_to_the_file() {
        let (a, _) = site("ext-learn-a", &[("system/jit-profile.bin", &profile::write(&profile_of(1, &[8])))]);
        let (b, _) = site("ext-learn-b", &[("system/jit-profile.bin", &profile::write(&profile_of(2, &[0])))]);
        let out = tmp("ext-learn-out").join("python.ext");
        let run = |sites: &[&Path]| {
            let words: Vec<String> = ["--out", out.to_str().unwrap()].into_iter().map(String::from)
                .chain(sites.iter().map(|p| p.display().to_string())).collect();
            learn(&Args::parse(&words, crate::LEARN_FLAGS).unwrap())
        };
        assert!(run(&[]).is_err());
        run(&[&a]).unwrap();
        run(&[&b]).unwrap();
        // An extender too: what a run added to one of its own
        let one = tmp("ext-learn-one").join("one.ext");
        add(&one, &profile_of(2, &[12]));
        add(&one, &profile_of(3, &[4]));
        run(&[&one]).unwrap();
        assert!(run(&[Path::new("/none.ext")]).unwrap_err().contains("/none.ext"));
        let e = read(&out).unwrap();
        assert_eq!(e.name, "python");
        assert_eq!(e.code.into_iter().collect::<Vec<_>>(), [(1, vec![8]), (2, vec![0, 12]), (3, vec![4])]);
    }
}
