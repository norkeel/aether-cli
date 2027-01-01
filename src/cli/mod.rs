//! The norkeel commands: the command line, the state every command shares,
//! and the helpers they have in common (scope, waiting, prompts).

mod auth;
mod catalog;
mod clusters;
mod kubeconfig;
mod network;
mod nodepools;
pub mod term;

use std::cell::{Cell, OnceCell, RefCell};
use std::future::Future;
use std::io::{BufRead, Write};
use std::path::PathBuf;
use std::pin::Pin;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use clap::{Args, Parser, Subcommand};
use serde::de::DeserializeOwned;
use serde_json::Value;
use tokio_util::sync::CancellationToken;
use uuid::Uuid;

use crate::api::{self, Client};
use crate::config::{self, Settings};
use crate::duration::GoDuration;
use crate::err;
use crate::error::{Error, Result};
use crate::models::Organization;
use crate::output::{self, Format, Table};

pub use self::auth::mask_token;
pub use self::clusters::version_reached;
pub use self::nodepools::{
    budget_for, node_range, parse_labels, parse_taint, parse_taints, pool_bounds,
};

/// The version `--version` prints and the User-Agent carries: the release
/// tag, set at build time, or "dev".
pub const VERSION: &str = match option_env!("NORKEEL_VERSION") {
    Some(v) => v,
    None => "dev",
};

/// A no-echo terminal prompt: reads one line, gives up when the token is
/// cancelled.
pub type SecretReader =
    Box<dyn Fn(CancellationToken) -> Pin<Box<dyn Future<Output = Result<String>>>>>;

/// Where a run reads and writes, and how it sees its environment: the real
/// process, or a test.
pub struct Io {
    pub stdin: Arc<Mutex<Box<dyn BufRead + Send>>>,
    pub out: Box<dyn Write>,
    pub err: Box<dyn Write>,
    pub getenv: Box<dyn Fn(&str) -> String>,
    /// Whether standard input is an interactive terminal.
    pub is_terminal: Box<dyn Fn() -> bool>,
    pub read_secret: SecretReader,
    /// How often --wait asks the API for news.
    pub poll_interval: Duration,
    /// Cancelled by Ctrl-C: the request in flight, a wait or a prompt gives up.
    pub cancel: CancellationToken,
}

impl Io {
    /// The process's own standard streams and environment.
    pub fn process(cancel: CancellationToken) -> Io {
        Io {
            stdin: Arc::new(Mutex::new(Box::new(std::io::BufReader::new(
                std::io::stdin(),
            )))),
            out: Box::new(std::io::stdout()),
            err: Box::new(std::io::stderr()),
            getenv: Box::new(|k| std::env::var(k).unwrap_or_default()),
            is_terminal: Box::new(term::stdin_is_terminal),
            read_secret: Box::new(|c| Box::pin(term::read_secret(c))),
            poll_interval: Duration::from_secs(5),
            cancel,
        }
    }
}

const LONG_ABOUT: &str = "norkeel manages Norkeel Kubernetes clusters from a terminal or a script,
over the same API the Bridge and the Terraform provider use.

Start with: norkeel auth login";

#[derive(Parser, Debug)]
#[command(
    name = "norkeel",
    version = VERSION,
    about = "Manage Norkeel clusters, node pools and kubeconfigs",
    long_about = LONG_ABOUT,
    disable_help_subcommand = true,
    allow_negative_numbers = true,
)]
struct Cli {
    /// API base URL (default https://api.norkeel.com; env NORKEEL_ENDPOINT)
    #[arg(
        long,
        global = true,
        value_name = "URL",
        default_value = "",
        hide_default_value = true
    )]
    endpoint: String,
    /// organization id or slug (env NORKEEL_ORGANIZATION_ID)
    #[arg(
        long,
        global = true,
        value_name = "ORG",
        default_value = "",
        hide_default_value = true
    )]
    org: String,
    /// output format: table, json or yaml
    #[arg(short = 'o', long, global = true, value_enum, default_value_t = Format::Table)]
    output: Format,
    #[command(subcommand)]
    cmd: Cmd,
}

#[derive(Subcommand, Debug)]
enum Cmd {
    /// Sign in with an API token, sign out, or show the sign-in
    Auth {
        #[command(subcommand)]
        cmd: auth::AuthCmd,
    },
    /// List organizations and pick the default
    #[command(visible_aliases = ["org", "organizations"])]
    Orgs {
        #[command(subcommand)]
        cmd: catalog::OrgsCmd,
    },
    /// List regions
    Regions,
    /// List the Kubernetes versions a cluster can be created on or upgraded to
    Versions,
    /// List, create, upgrade and delete clusters
    #[command(visible_alias = "cluster")]
    Clusters {
        #[command(subcommand)]
        cmd: clusters::ClustersCmd,
    },
    /// List, create, scale and delete a cluster's node pools
    #[command(visible_aliases = ["nodepool", "pools", "np"])]
    Nodepools(nodepools::NodepoolsArgs),
    /// Show and change who may reach a cluster's API (authorized networks)
    #[command(long_about = network::LONG_ABOUT)]
    Network {
        #[command(subcommand)]
        cmd: network::NetworkCmd,
    },
    /// Download a kubeconfig for a cluster
    #[command(long_about = kubeconfig::LONG_ABOUT)]
    Kubeconfig(kubeconfig::KubeconfigArgs),
}

/// The --wait and --timeout flags.
#[derive(Args, Debug, Clone, Copy)]
pub(crate) struct WaitArgs {
    /// wait until the change is done (see the command's help)
    #[arg(long)]
    wait: bool,
    /// how long --wait waits
    #[arg(long, default_value = "30m0s", value_parser = crate::duration::parse, allow_hyphen_values = true)]
    timeout: GoDuration,
}

impl WaitArgs {
    /// How long to wait, or None without --wait. A timeout that is not
    /// positive is refused before the command sends anything: the wait would
    /// give up at once, after the change had already been requested.
    fn timeout(&self) -> Result<Option<Duration>> {
        if !self.wait {
            return Ok(None);
        }
        match self.timeout.to_std() {
            Some(t) => Ok(Some(t)),
            None => Err(err!("--timeout must be positive, got {}", self.timeout)),
        }
    }
}

/// Runs the CLI with `args` (the program name first) and returns the exit code.
pub async fn run(args: Vec<String>, io: Io) -> i32 {
    let cli = match Cli::try_parse_from(args) {
        Ok(c) => c,
        Err(e) => {
            use clap::error::ErrorKind;
            let text = e.render().to_string();
            return match e.kind() {
                ErrorKind::DisplayHelp | ErrorKind::DisplayVersion => {
                    let mut out = io.out;
                    let _ = out.write_all(text.as_bytes());
                    0
                }
                _ => {
                    let mut w = io.err;
                    let _ = w.write_all(text.as_bytes());
                    1
                }
            };
        }
    };
    // The settings file is read before any command runs, and a file that
    // cannot be used stops every command.
    let loaded = config::path(&*io.getenv).and_then(|p| config::load(&p).map(|f| (p, f)));
    let app = match loaded {
        Ok((cfg_path, file)) => App::new(&cli, io, cfg_path, file),
        Err(e) => {
            let mut w = io.err;
            let _ = writeln!(w, "Error: {e}");
            return 1;
        }
    };
    match app.dispatch(cli.cmd).await {
        Ok(()) => {
            let _ = app.io.out.borrow_mut().flush();
            0
        }
        Err(e) => {
            let _ = app.io.out.borrow_mut().flush();
            app.eprintln(format_args!("Error: {e}"));
            1
        }
    }
}

/// The parts of [`Io`] a command uses, behind cells so every command method
/// can take `&self`.
pub(crate) struct AppIo {
    stdin: Arc<Mutex<Box<dyn BufRead + Send>>>,
    out: RefCell<Box<dyn Write>>,
    err: RefCell<Box<dyn Write>>,
    getenv: Box<dyn Fn(&str) -> String>,
    is_terminal: Box<dyn Fn() -> bool>,
    read_secret: SecretReader,
    poll_interval: Duration,
    cancel: CancellationToken,
}

/// The state every command shares.
pub(crate) struct App {
    io: AppIo,
    flag_org: String,
    output: Format,
    cfg_path: PathBuf,
    file: config::File,
    s: Settings,
    api: OnceCell<Client>,
    org: Cell<Option<Uuid>>,
}

impl App {
    /// Resolves the settings from the flags, the environment and the loaded
    /// settings file. It makes no request.
    fn new(cli: &Cli, io: Io, cfg_path: PathBuf, file: config::File) -> App {
        let s = config::resolve(&cli.endpoint, &cli.org, &*io.getenv, &file);
        App {
            io: AppIo {
                stdin: io.stdin,
                out: RefCell::new(io.out),
                err: RefCell::new(io.err),
                getenv: io.getenv,
                is_terminal: io.is_terminal,
                read_secret: io.read_secret,
                poll_interval: io.poll_interval,
                cancel: io.cancel,
            },
            flag_org: cli.org.clone(),
            output: cli.output,
            cfg_path,
            file,
            s,
            api: OnceCell::new(),
            org: Cell::new(None),
        }
    }

    async fn dispatch(&self, cmd: Cmd) -> Result<()> {
        match cmd {
            Cmd::Auth { cmd } => self.auth(cmd).await,
            Cmd::Orgs { cmd } => self.orgs(cmd).await,
            Cmd::Regions => self.regions().await,
            Cmd::Versions => self.versions().await,
            Cmd::Clusters { cmd } => self.clusters(cmd).await,
            Cmd::Nodepools(a) => self.nodepools(a).await,
            Cmd::Network { cmd } => self.network(cmd).await,
            Cmd::Kubeconfig(a) => self.kubeconfig(a).await,
        }
    }

    /// Writes to standard output.
    fn out(&self, s: impl std::fmt::Display) -> Result<()> {
        self.write_out(|w| write!(w, "{s}"))
    }

    /// Runs `f` on standard output, reporting a failed write.
    fn write_out(&self, f: impl FnOnce(&mut dyn Write) -> std::io::Result<()>) -> Result<()> {
        f(&mut **self.io.out.borrow_mut()).map_err(|e| err!("cannot write the output: {e}"))
    }

    /// Writes a line to standard error; a failure to is ignored, as there is
    /// nowhere left to report it.
    fn eprintln(&self, s: impl std::fmt::Display) {
        let _ = writeln!(self.io.err.borrow_mut(), "{s}");
    }

    fn eprint(&self, s: impl std::fmt::Display) {
        let mut w = self.io.err.borrow_mut();
        let _ = write!(w, "{s}");
        let _ = w.flush();
    }

    fn getenv(&self, k: &str) -> String {
        (self.io.getenv)(k)
    }

    /// The API client, built once from the settings. It sends the token when
    /// there is one; public endpoints need none.
    fn api_client(&self) -> Result<&Client> {
        if let Some(c) = self.api.get() {
            return Ok(c);
        }
        let c = self.new_client(&self.s.token)?;
        Ok(self.api.get_or_init(|| c))
    }

    /// A client for the resolved endpoint that sends `token`.
    fn new_client(&self, token: &str) -> Result<Client> {
        Client::new(
            &self.s.endpoint,
            token,
            &format!("norkeel-cli/{VERSION}"),
            self.io.cancel.clone(),
        )
    }

    /// The API client for calls that need a token.
    fn client(&self) -> Result<&Client> {
        if self.s.token.is_empty() {
            let mut msg = format!(
                "not signed in: run `norkeel auth login`, or set {}",
                config::ENV_TOKEN
            );
            if !self.s.saved_endpoint.is_empty() {
                msg += &format!(
                    " (the saved token is for {}, not {})",
                    self.s.saved_endpoint, self.s.endpoint
                );
            }
            return Err(Error::Msg(msg));
        }
        self.api_client()
    }

    /// The client and organization path an organization's call needs:
    /// `/api/v1/organizations/<id>`.
    async fn scope(&self) -> Result<(&Client, String)> {
        let c = self.client()?;
        let org = self.org_id().await?;
        Ok((c, format!("/api/v1/organizations/{org}")))
    }

    /// Resolves the organization: --org / env / settings file (an id or a
    /// slug), or the token's only organization.
    async fn org_id(&self) -> Result<Uuid> {
        if let Some(id) = self.org.get() {
            return Ok(id);
        }
        if let Ok(id) = Uuid::parse_str(&self.s.organization_id) {
            self.org.set(Some(id));
            return Ok(id);
        }
        let orgs = self.list_orgs().await?;
        let id = if !self.s.organization_id.is_empty() {
            find_org(&orgs, &self.s.organization_id)?.v.id
        } else {
            match orgs.len() {
                1 => orgs[0].v.id,
                0 => return Err("this token sees no organization".into()),
                _ => {
                    return Err(
                        "this token sees several organizations: pick one with --org, or `norkeel orgs use <slug>`".into()
                    );
                }
            }
        };
        self.org.set(Some(id));
        Ok(id)
    }

    async fn list_orgs(&self) -> Result<Vec<Obj<Organization>>> {
        self.list_orgs_with(self.client()?).await
    }

    /// The organizations the token of `c` sees.
    async fn list_orgs_with(&self, c: &Client) -> Result<Vec<Obj<Organization>>> {
        Obj::all(c.list("/api/v1/organizations", &[]).await?)
    }

    /// Prints a list: the table, or the API's objects as JSON or YAML.
    fn print(&self, data: &Value, t: &Table) -> Result<()> {
        self.write_out(|w| output::print(w, self.output, data, t))
    }

    /// Prints one object: as JSON or YAML, or the label/value pairs for the
    /// table format.
    fn print_object(
        &self,
        data: &Value,
        pairs: impl FnOnce() -> Vec<(String, String)>,
    ) -> Result<()> {
        if self.output != Format::Table {
            return self.print(data, &Table::default());
        }
        self.write_out(|w| output::fields(w, &pairs()))
    }

    /// Calls `step` every poll interval until it reports done, returns an
    /// error, or `timeout` passes. Each new status is printed once to stderr,
    /// so a script's stdout stays clean.
    async fn poll(
        &self,
        what: &str,
        timeout: Duration,
        mut step: impl AsyncFnMut() -> Result<(String, bool)>,
    ) -> Result<()> {
        let deadline = tokio::time::Instant::now() + timeout;
        let cancel = &self.io.cancel;
        let mut last = String::new();
        let stopped = |last: &str| {
            err!(
                "stopped waiting for {what} (last status {last:?}); the operation goes on in the background: interrupted"
            )
        };
        let gave_up = |last: &str| {
            err!(
                "gave up waiting for {what} after {} (last status {last:?}); the operation goes on in the background",
                GoDuration::from_std(timeout)
            )
        };
        loop {
            let r = tokio::select! {
                biased;
                _ = cancel.cancelled() => return Err(stopped(&last)),
                _ = tokio::time::sleep_until(deadline) => return Err(gave_up(&last)),
                r = step() => r,
            };
            match r {
                Err(Error::Interrupted) => return Err(stopped(&last)),
                Err(e) => return Err(e),
                Ok((status, done)) => {
                    if status != last {
                        self.eprintln(format_args!("{what}: {status}"));
                        last = status;
                    }
                    if done {
                        return Ok(());
                    }
                }
            }
            tokio::select! {
                biased;
                _ = cancel.cancelled() => return Err(stopped(&last)),
                _ = tokio::time::sleep_until(deadline) => return Err(gave_up(&last)),
                _ = tokio::time::sleep(self.io.poll_interval) => {}
            }
        }
    }

    /// Polls `get` until the API answers 404. A teardown that reads "failed"
    /// will not reach 404, so it ends the wait with its message instead of
    /// polling until the timeout.
    async fn wait_gone(&self, what: &str, timeout: Duration, path: &str) -> Result<()> {
        let c = self.client()?;
        self.poll(what, timeout, async || match c.get(path, &[]).await {
            Err(e) if e.is_not_found() => Ok(("deleted".into(), true)),
            Err(e) => Err(e),
            Ok(v) => {
                let status = str_field(&v, "status");
                if status == "failed" {
                    return Err(err!(
                        "{what} is failed: {}",
                        str_field(&v, "status_message")
                    ));
                }
                Ok((status, false))
            }
        })
        .await
    }

    /// Reads one line of standard input, giving up when Ctrl-C is pressed.
    /// At the end of the input it is "" (or the last line, without a newline).
    async fn read_line(&self) -> Result<String> {
        let stdin = self.io.stdin.clone();
        let read = tokio::task::spawn_blocking(move || {
            let mut line = String::new();
            let mut r = stdin.lock().unwrap_or_else(|e| e.into_inner());
            let res = r.read_line(&mut line);
            (line, res)
        });
        tokio::select! {
            biased;
            _ = self.io.cancel.cancelled() => Err(Error::Interrupted),
            r = read => match r.map_err(|e| err!("cannot read standard input: {e}"))? {
                (line, Err(e)) if line.is_empty() => Err(err!("cannot read standard input: {e}")),
                (line, _) => Ok(line),
            },
        }
    }

    /// Asks the user to type `name` before a delete.
    async fn confirm_delete(&self, yes: bool, kind: &str, name: &str) -> Result<()> {
        self.confirm(
            yes,
            name,
            &format!("delete {kind} {name:?}"),
            &format!("This deletes {kind} {name:?} and everything on it."),
            "nothing was deleted",
        )
        .await
    }

    /// Asks the user to type `name` before `action`. --yes skips it; without a
    /// terminal there is nobody to ask, so the command refuses. `unchanged` is
    /// what an answer other than the name ends with.
    async fn confirm(
        &self,
        yes: bool,
        name: &str,
        action: &str,
        warning: &str,
        unchanged: &str,
    ) -> Result<()> {
        if yes {
            return Ok(());
        }
        if !(self.io.is_terminal)() {
            return Err(err!(
                "refusing to {action} without --yes (standard input is not a terminal)"
            ));
        }
        self.eprint(format_args!("{warning} Type its name to confirm: "));
        let line = match self.read_line().await {
            Err(Error::Interrupted) => {
                self.eprintln("");
                return Err(err!("interrupted; {unchanged}"));
            }
            Err(_) => String::new(),
            Ok(l) => l,
        };
        if line.trim() != name {
            return Err(err!("the name did not match; {unchanged}"));
        }
        Ok(())
    }
}

/// An API object: its typed view, for the table and the logic, and the API's
/// own JSON, printed for -o json and yaml so scripts see every field.
#[derive(Debug, Clone)]
pub(crate) struct Obj<T> {
    pub raw: Value,
    pub v: T,
}

impl<T: DeserializeOwned> Obj<T> {
    fn new(raw: Value) -> Result<Obj<T>> {
        let v = api::decode(&raw)?;
        Ok(Obj { raw, v })
    }

    fn all(items: Vec<Value>) -> Result<Vec<Obj<T>>> {
        items.into_iter().map(Obj::new).collect()
    }
}

/// The JSON array of a list's objects.
fn raw_list<T>(items: &[Obj<T>]) -> Value {
    Value::Array(items.iter().map(|o| o.raw.clone()).collect())
}

/// Picks an organization by id or slug.
fn find_org<'a>(orgs: &'a [Obj<Organization>], r: &str) -> Result<&'a Obj<Organization>> {
    orgs.iter()
        .find(|o| o.v.id.to_string() == r || o.v.slug == r)
        .ok_or_else(|| err!("no organization {r:?} for this token; see `norkeel orgs list`"))
}

/// A string field of a JSON object, or "" when it is missing or not a string.
fn str_field(v: &Value, k: &str) -> String {
    v.get(k)
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_string()
}

/// A timestamp as Go's RFC 3339 format shows it: without fractional seconds.
fn rfc3339(s: &str) -> String {
    let Some(t) = s.find('T') else {
        return s.to_string();
    };
    let Some(dot) = s[t..].find('.').map(|i| i + t) else {
        return s.to_string();
    };
    let end = s[dot + 1..]
        .find(|c: char| !c.is_ascii_digit())
        .map_or(s.len(), |i| i + dot + 1);
    format!("{}{}", &s[..dot], &s[end..])
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rfc3339_drops_fractional_seconds() {
        assert_eq!(
            rfc3339("2026-12-15T10:00:00.123456Z"),
            "2026-12-15T10:00:00Z"
        );
        assert_eq!(
            rfc3339("2026-12-15T10:00:00+02:00"),
            "2026-12-15T10:00:00+02:00"
        );
        assert_eq!(
            rfc3339("2026-12-15T10:00:00.5+02:00"),
            "2026-12-15T10:00:00+02:00"
        );
        assert_eq!(rfc3339(""), "");
    }

    #[test]
    fn command_line_is_valid() {
        use clap::CommandFactory;
        Cli::command().debug_assert();
    }
}
