//! The settings file, and how each setting is resolved: from a command-line
//! flag, an environment variable, the settings file, then the built-in default.
//!
//! The file holds an API token, so it is written with mode 0600 inside a 0700
//! directory, and a file that others can read is refused rather than used.

use std::io::Write;
use std::path::{Path, PathBuf};

use serde::{Deserialize, Serialize};

/// The production API.
pub const DEFAULT_ENDPOINT: &str = "https://api.norkeel.com";

/// Environment variables, the same names the Terraform provider reads.
pub const ENV_TOKEN: &str = "NORKEEL_API_TOKEN";
pub const ENV_ENDPOINT: &str = "NORKEEL_ENDPOINT";
pub const ENV_ORG: &str = "NORKEEL_ORGANIZATION_ID";
pub const ENV_CONFIG: &str = "NORKEEL_CONFIG";

/// The on-disk settings file.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct File {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub endpoint: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub token: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub organization_id: String,
}

/// The settings file's path: `$NORKEEL_CONFIG`, or
/// `<user config dir>/norkeel/config.json`.
pub fn path(getenv: &dyn Fn(&str) -> String) -> Result<PathBuf, String> {
    let p = getenv(ENV_CONFIG);
    if !p.is_empty() {
        return Ok(PathBuf::from(p));
    }
    let dir = dirs::config_dir().ok_or("cannot find the user config directory")?;
    Ok(dir.join("norkeel").join("config.json"))
}

/// Reads the settings file. A missing file is an empty [`File`], not an error.
pub fn load(path: &Path) -> Result<File, String> {
    let meta = match std::fs::metadata(path) {
        Ok(m) => m,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(File::default()),
        Err(e) => return Err(format!("{}: {e}", path.display())),
    };
    check_private(path, &meta)?;
    let b = std::fs::read(path).map_err(|e| format!("{}: {e}", path.display()))?;
    serde_json::from_slice(&b).map_err(|e| format!("{} is not valid JSON: {e}", path.display()))
}

#[cfg(unix)]
fn check_private(path: &Path, meta: &std::fs::Metadata) -> Result<(), String> {
    use std::os::unix::fs::PermissionsExt;
    let perm = meta.permissions().mode() & 0o777;
    if perm & 0o077 != 0 {
        return Err(format!(
            "{} holds an API token but others can read it (mode {perm:04o}); run: chmod 600 {}",
            path.display(),
            path.display()
        ));
    }
    Ok(())
}

// Windows has no Unix permission bits to check.
#[cfg(not(unix))]
fn check_private(_: &Path, _: &std::fs::Metadata) -> Result<(), String> {
    Ok(())
}

/// Writes the settings file with mode 0600, replacing it atomically.
pub fn save(path: &Path, f: &File) -> Result<(), String> {
    if let Some(dir) = path.parent().filter(|d| !d.as_os_str().is_empty()) {
        create_private_dir(dir).map_err(|e| format!("{}: {e}", dir.display()))?;
    }
    let mut b = serde_json::to_vec_pretty(f).map_err(|e| e.to_string())?;
    b.push(b'\n');
    write_private(path, &b)
}

#[cfg(unix)]
fn create_private_dir(dir: &Path) -> std::io::Result<()> {
    use std::os::unix::fs::DirBuilderExt;
    std::fs::DirBuilder::new()
        .recursive(true)
        .mode(0o700)
        .create(dir)
}

#[cfg(not(unix))]
fn create_private_dir(dir: &Path) -> std::io::Result<()> {
    std::fs::create_dir_all(dir)
}

/// Replaces `path` with `data`, readable by the owner only (0600). It writes a
/// temporary file in the same directory and renames it, so a reader never
/// sees a half-written file and the data is never briefly world-readable
/// under the umask.
pub fn write_private(path: &Path, data: &[u8]) -> Result<(), String> {
    let err = |e: std::io::Error| format!("{}: {e}", path.display());
    let dir = match path.parent() {
        Some(d) if !d.as_os_str().is_empty() => d,
        _ => Path::new("."),
    };
    // tempfile creates the file with mode 0600 on Unix.
    let mut tmp = tempfile::Builder::new()
        .prefix(".norkeel-")
        .suffix(".tmp")
        .tempfile_in(dir)
        .map_err(err)?;
    tmp.write_all(data).map_err(err)?;
    tmp.as_file().sync_all().map_err(err)?;
    tmp.persist(path).map_err(|e| err(e.error))?;
    Ok(())
}

/// The resolved values one command runs with.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct Settings {
    pub endpoint: String,
    pub token: String,
    pub organization_id: String,
    /// Where the token came from, for `auth status`.
    pub token_source: String,
    /// Set when the settings file holds a token for another endpoint than the
    /// one resolved, which is therefore not used.
    pub saved_endpoint: String,
}

fn or<'a>(vals: &[&'a str]) -> &'a str {
    vals.iter().copied().find(|v| !v.is_empty()).unwrap_or("")
}

/// The endpoint a settings file's token and organization belong to.
pub fn saved_endpoint(f: &File) -> &str {
    or(&[&f.endpoint, DEFAULT_ENDPOINT])
}

/// Picks each setting from flag, environment, file, then default.
///
/// The saved token and organization belong to the endpoint they were saved
/// with: when `--endpoint` or the environment points elsewhere they are not
/// used, so a production token is never sent to another API by accident.
pub fn resolve(
    flag_endpoint: &str,
    flag_org: &str,
    getenv: &dyn Fn(&str) -> String,
    f: &File,
) -> Settings {
    let saved = saved_endpoint(f);
    let env_endpoint = getenv(ENV_ENDPOINT);
    let mut s = Settings {
        endpoint: or(&[flag_endpoint, &env_endpoint, saved]).to_string(),
        ..Default::default()
    };
    let (mut token, mut org) = (f.token.as_str(), f.organization_id.as_str());
    if !same_endpoint(&s.endpoint, saved) {
        if !token.is_empty() {
            s.saved_endpoint = saved.to_string();
        }
        (token, org) = ("", "");
    }
    let env_org = getenv(ENV_ORG);
    s.organization_id = or(&[flag_org, &env_org, org]).to_string();
    let env_token = getenv(ENV_TOKEN);
    if !env_token.is_empty() {
        s.token = env_token;
        s.token_source = format!("the {ENV_TOKEN} environment variable");
    } else if !token.is_empty() {
        s.token = token.to_string();
        s.token_source = "the settings file".into();
    }
    s
}

/// Whether two API base URLs are the same, ignoring a trailing slash.
pub fn same_endpoint(a: &str, b: &str) -> bool {
    a.trim_end_matches('/') == b.trim_end_matches('/')
}

#[cfg(test)]
mod tests {
    use super::*;

    fn no_env(_: &str) -> String {
        String::new()
    }

    fn file(endpoint: &str, token: &str, org: &str) -> File {
        File {
            endpoint: endpoint.into(),
            token: token.into(),
            organization_id: org.into(),
        }
    }

    #[test]
    fn resolve_order() {
        let env = std::cell::RefCell::new(std::collections::HashMap::<String, String>::new());
        let getenv = |k: &str| env.borrow().get(k).cloned().unwrap_or_default();
        let f = file("https://file", "file-token", "file-org");

        let s = resolve("", "", &getenv, &File::default());
        assert_eq!(
            (s.endpoint.as_str(), s.token.as_str()),
            (DEFAULT_ENDPOINT, "")
        );
        let s = resolve("", "", &getenv, &f);
        assert_eq!(
            (
                s.endpoint.as_str(),
                s.token.as_str(),
                s.organization_id.as_str()
            ),
            ("https://file", "file-token", "file-org")
        );
        for (k, v) in [
            (ENV_ENDPOINT, "https://env"),
            (ENV_TOKEN, "env-token"),
            (ENV_ORG, "env-org"),
        ] {
            env.borrow_mut().insert(k.into(), v.into());
        }
        let s = resolve("", "", &getenv, &f);
        assert_eq!(
            (
                s.endpoint.as_str(),
                s.token.as_str(),
                s.organization_id.as_str()
            ),
            ("https://env", "env-token", "env-org")
        );
        let s = resolve("https://flag", "flag-org", &getenv, &f);
        assert_eq!(
            (s.endpoint.as_str(), s.organization_id.as_str()),
            ("https://flag", "flag-org")
        );
    }

    #[test]
    fn save_load_round_trip_and_mode() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("sub").join("config.json");
        let want = file("https://x", "t", "o");
        save(&path, &want).unwrap();
        assert_eq!(load(&path).unwrap(), want);
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = |p: &Path| std::fs::metadata(p).unwrap().permissions().mode() & 0o777;
            assert_eq!(mode(&path), 0o600);
            assert_eq!(mode(path.parent().unwrap()), 0o700);
        }
    }

    #[cfg(unix)]
    #[test]
    fn load_refuses_readable_by_others() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.json");
        std::fs::write(&path, r#"{"token":"t"}"#).unwrap();
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o644)).unwrap();
        let e = load(&path).unwrap_err();
        assert!(e.contains("chmod 600"), "{e}");
    }

    #[test]
    fn load_missing_is_empty() {
        let dir = tempfile::tempdir().unwrap();
        assert_eq!(
            load(&dir.path().join("none.json")).unwrap(),
            File::default()
        );
    }

    #[test]
    fn saved_token_only_for_its_endpoint() {
        let f = file("https://api.example/", "t", "o");
        let s = resolve("https://api.example", "", &no_env, &f);
        assert_eq!((s.token.as_str(), s.organization_id.as_str()), ("t", "o"));
        let s = resolve("https://dev.example", "", &no_env, &f);
        assert_eq!(
            (
                s.token.as_str(),
                s.organization_id.as_str(),
                s.saved_endpoint.as_str()
            ),
            ("", "", "https://api.example/")
        );
        // A file without an endpoint was saved for the default one.
        assert_eq!(resolve("", "", &no_env, &file("", "t", "")).token, "t");
    }

    #[test]
    fn path_from_env_and_default() {
        let env = |k: &str| {
            if k == ENV_CONFIG {
                "/custom/norkeel.json".to_string()
            } else {
                String::new()
            }
        };
        assert_eq!(path(&env).unwrap(), PathBuf::from("/custom/norkeel.json"));
        if let Some(dir) = dirs::config_dir() {
            assert_eq!(
                path(&no_env).unwrap(),
                dir.join("norkeel").join("config.json")
            );
        }
    }

    #[test]
    fn load_errors() {
        let dir = tempfile::tempdir().unwrap();
        let bad = dir.path().join("bad.json");
        write_private(&bad, b"{").unwrap();
        let e = load(&bad).unwrap_err();
        assert!(e.contains("is not valid JSON"), "{e}");
        if cfg!(windows) {
            return;
        }
        // A path under a regular file cannot be stat'ed, and is not "missing".
        assert!(
            load(&bad.join("config.json")).is_err(),
            "path under a file loaded as empty"
        );
        // A directory in the file's place is not readable as one.
        let sub = dir.path().join("sub");
        std::fs::create_dir(&sub).unwrap();
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(&sub, std::fs::Permissions::from_mode(0o700)).unwrap();
        }
        assert!(load(&sub).is_err(), "a directory loaded as a settings file");
    }

    #[test]
    fn save_errors() {
        let dir = tempfile::tempdir().unwrap();
        let f = dir.path().join("file");
        std::fs::write(&f, b"").unwrap();
        assert!(
            save(&f.join("config.json"), &file("", "t", "")).is_err(),
            "save under a file succeeded"
        );
        assert!(write_private(&dir.path().join("missing").join("kc.yaml"), b"x").is_err());
    }

    #[test]
    fn write_private_replaces_and_leaves_no_temp_file() {
        let dir = tempfile::tempdir().unwrap();
        let p = dir.path().join("kc.yaml");
        std::fs::write(&p, "old contents").unwrap();
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(&p, std::fs::Permissions::from_mode(0o644)).unwrap();
        }
        write_private(&p, b"new").unwrap();
        assert_eq!(std::fs::read_to_string(&p).unwrap(), "new");
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            assert_eq!(
                std::fs::metadata(&p).unwrap().permissions().mode() & 0o777,
                0o600
            );
        }
        let count = || std::fs::read_dir(dir.path()).unwrap().count();
        assert_eq!(count(), 1, "the directory holds more than the file");
        // Renaming over a directory fails, and the temporary file is removed.
        let sub = dir.path().join("sub");
        std::fs::create_dir(&sub).unwrap();
        assert!(
            write_private(&sub, b"x").is_err(),
            "write_private replaced a directory"
        );
        assert_eq!(count(), 2, "a temporary file was left behind");
    }

    #[test]
    fn resolve_details() {
        // Without a saved token there is nothing to warn about on another endpoint.
        let s = resolve(
            "https://dev.example",
            "",
            &no_env,
            &file("https://api.example", "", "o"),
        );
        assert_eq!(
            (s.saved_endpoint.as_str(), s.organization_id.as_str()),
            ("", "")
        );
        // The environment token is used on any endpoint, and says so.
        let env = |k: &str| {
            if k == ENV_TOKEN {
                "env".to_string()
            } else {
                String::new()
            }
        };
        let s = resolve("https://dev.example", "", &env, &file("", "saved", ""));
        assert_eq!(s.token, "env");
        assert!(s.token_source.contains(ENV_TOKEN));
        assert_eq!(s.saved_endpoint, DEFAULT_ENDPOINT);
        assert_eq!(
            resolve("", "", &no_env, &file("", "saved", "")).token_source,
            "the settings file"
        );
    }

    #[test]
    fn same_endpoint_cases() {
        for (a, b, want) in [
            ("https://api.example", "https://api.example/", true),
            ("https://api.example//", "https://api.example", true),
            ("https://api.example", "https://dev.api.example", false),
            ("https://api.example", "http://api.example", false),
        ] {
            assert_eq!(same_endpoint(a, b), want, "{a} {b}");
        }
    }
}
