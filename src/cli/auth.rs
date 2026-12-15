//! norkeel auth: sign in with an API token, sign out, show the sign-in.

use clap::Subcommand;
use serde_json::{Map, Value};

use super::{App, find_org};
use crate::config::{self, DEFAULT_ENDPOINT, ENV_TOKEN};
use crate::err;
use crate::error::{Error, Result};
use crate::models::Organization;

const LOGIN_ABOUT: &str =
    "Sign in with an API token. Create one in the Bridge under Settings → API Tokens.

The token is checked against the API, then saved in the settings file
(mode 0600). With --with-token the token is read from standard input, for
scripts:  norkeel auth login --with-token < token.txt

When the token sees exactly one organization, it becomes the default.
The token is saved with the endpoint it was checked against and is only
sent there, so  norkeel --endpoint https://dev.api.norkeel.com auth login
signs in to dev.";

const STATUS_ABOUT: &str = "Show the endpoint, where the token comes from, and the organization.
It exits non-zero when there is no token for the endpoint, so a script can
check  norkeel auth status >/dev/null  before it runs other commands.";

#[derive(Subcommand, Debug)]
pub enum AuthCmd {
    /// Sign in with an API token from the Bridge
    #[command(long_about = LOGIN_ABOUT)]
    Login {
        /// read the token from standard input
        #[arg(long)]
        with_token: bool,
    },
    /// Remove the saved token (it stays valid until revoked in the Bridge)
    Logout,
    /// Show the endpoint, where the token comes from, and the organization
    #[command(long_about = STATUS_ABOUT)]
    Status,
}

impl App {
    pub(super) async fn auth(&self, cmd: AuthCmd) -> Result<()> {
        match cmd {
            AuthCmd::Login { with_token } => self.login(with_token).await,
            AuthCmd::Logout => self.logout(),
            AuthCmd::Status => self.status().await,
        }
    }

    async fn login(&self, with_token: bool) -> Result<()> {
        let token = self.read_token(with_token).await?;
        let endpoint = &self.s.endpoint;
        // The token is checked against the endpoint it is saved with.
        let c = crate::api::Client::new(
            endpoint,
            &token,
            &format!("norkeel-cli/{}", super::VERSION),
            self.io.cancel.clone(),
        )?;
        let orgs =
            super::Obj::<Organization>::all(c.list("/api/v1/organizations", &[]).await.map_err(
                |e| match e {
                    Error::Interrupted => e,
                    e => err!("the token was not accepted by {endpoint}: {e}"),
                },
            )?)?;
        // The token is saved with the endpoint it was checked against, and is
        // only used for that endpoint.
        let mut f = config::File {
            endpoint: endpoint.clone(),
            token,
            organization_id: String::new(),
        };
        if !self.flag_org.is_empty() {
            f.organization_id = find_org(&orgs, &self.flag_org)?.v.id.to_string();
        } else if orgs.len() == 1 {
            f.organization_id = orgs[0].v.id.to_string();
        } else if config::same_endpoint(or_default(&self.file.endpoint), endpoint) {
            // Keep the saved default only if the new token sees it.
            if find_org(&orgs, &self.file.organization_id).is_ok() {
                f.organization_id = self.file.organization_id.clone();
            }
        }
        config::save(&self.cfg_path, &f)?;
        self.out(format_args!(
            "Signed in to {endpoint}. The token sees {} organization(s).\n",
            orgs.len()
        ))?;
        if orgs.len() == 1 {
            self.out(format_args!(
                "Organization: {} ({})\n",
                orgs[0].v.name, orgs[0].v.slug
            ))?;
        } else if f.organization_id.is_empty() {
            self.out("Pick one with: norkeel orgs use <slug>\n")?;
        }
        if !self.getenv(ENV_TOKEN).is_empty() {
            self.eprintln(format_args!(
                "Note: {ENV_TOKEN} is set and takes precedence over the saved token."
            ));
        }
        Ok(())
    }

    async fn read_token(&self, from_stdin: bool) -> Result<String> {
        let token = if from_stdin || !(self.io.is_terminal)() {
            if !from_stdin {
                // Without a terminal there is no prompt to show; say what the
                // command is waiting for rather than hanging silently.
                self.eprintln("Standard input is not a terminal: reading the API token from it.");
            }
            let line = self.read_line().await?;
            if line.is_empty() {
                return Err("no token on standard input".into());
            }
            line
        } else {
            self.eprint("API token (from the Bridge, Settings → API Tokens): ");
            let t = (self.io.read_secret)(self.io.cancel.clone()).await;
            self.eprintln("");
            t?
        };
        let token = token.trim();
        if token.is_empty() {
            return Err("the token is empty".into());
        }
        Ok(token.to_string())
    }

    fn logout(&self) -> Result<()> {
        if self.file.token.is_empty() {
            return self.out("No token is saved.\n");
        }
        let (s, saved) = (&self.s, &self.s.saved_endpoint);
        if !saved.is_empty() {
            return self.out(format_args!(
                "No token is saved for {} (the saved token is for {saved}; run logout with --endpoint {saved} to remove it).\n",
                s.endpoint
            ));
        }
        let f = config::File {
            token: String::new(),
            ..self.file.clone()
        };
        config::save(&self.cfg_path, &f)?;
        self.out(format_args!(
            "Removed the saved token from {}.\nThe token itself is still valid: revoke it in the Bridge under Settings → API Tokens if it is no longer needed.\n",
            self.cfg_path.display()
        ))
    }

    async fn status(&self) -> Result<()> {
        let s = &self.s;
        let cfg = self.cfg_path.display().to_string();
        let mut st = Map::new();
        st.insert("endpoint".into(), s.endpoint.clone().into());
        st.insert("settings_file".into(), cfg.clone().into());
        let mut org: Option<super::Obj<Organization>> = None;
        let mut org_err: Option<Error> = None;
        if !s.token.is_empty() {
            st.insert("token".into(), mask_token(&s.token).into());
            st.insert("token_source".into(), s.token_source.clone().into());
            match self.current_org().await {
                Ok(o) => {
                    st.insert("organization".into(), o.raw.clone());
                    org = Some(o);
                }
                Err(e) => org_err = Some(e),
            }
        }
        let pairs = || {
            let mut p = vec![
                ("Endpoint".to_string(), s.endpoint.clone()),
                ("Settings file".into(), cfg.clone()),
            ];
            let token = if !s.token.is_empty() {
                format!("{} from {}", mask_token(&s.token), s.token_source)
            } else if !s.saved_endpoint.is_empty() {
                format!(
                    "none for this endpoint (the saved token is for {})",
                    s.saved_endpoint
                )
            } else {
                "none (run `norkeel auth login`)".into()
            };
            p.push(("Token".into(), token));
            if let Some(o) = &org {
                p.push((
                    "Organization".into(),
                    format!("{} ({}, {})", o.v.name, o.v.slug, o.v.id),
                ));
            } else if org_err.is_some() && !s.organization_id.is_empty() {
                // The organization asked for is the likeliest culprit.
                p.push((
                    "Organization".into(),
                    format!("{} (could not be read: see the error)", s.organization_id),
                ));
            }
            p
        };
        // Print what is known even when the organization lookup failed: the
        // endpoint, the token and the organization asked for are the first
        // things to check then. The lookup's error is the one to report; a
        // print error only matters when there is none.
        let printed = self.print_object(&Value::Object(st.clone()), pairs);
        if s.token.is_empty() {
            printed?;
            if !s.saved_endpoint.is_empty() {
                return Err(err!(
                    "not signed in to {} (the saved token is for {})",
                    s.endpoint,
                    s.saved_endpoint
                ));
            }
            return Err("not signed in".into());
        }
        match org_err {
            Some(e) => Err(e),
            None => printed,
        }
    }

    /// The organization the settings resolve to.
    async fn current_org(&self) -> Result<super::Obj<Organization>> {
        let (c, org) = self.scope().await?;
        super::Obj::new(c.get(&org, &[]).await?)
    }
}

fn or_default(endpoint: &str) -> &str {
    if endpoint.is_empty() {
        DEFAULT_ENDPOINT
    } else {
        endpoint
    }
}

/// Shows the same non-secret prefix the Bridge lists a token by ("norkeel_"
/// and 8 more characters, as the API mints it), so the two can be matched. A
/// token not in that form (norkeel_ or, from before the rename, aether_, then
/// hex), or too short for those 8 characters to be a small part of it, is not
/// shown at all: anything else, such as a JWT, could carry secret characters
/// before its first underscore.
pub fn mask_token(t: &str) -> String {
    const SHOWN: usize = 8;
    let Some((brand, rest)) = t.split_once('_') else {
        return "****".into();
    };
    if (brand != "norkeel" && brand != "aether")
        || rest.len() < 4 * SHOWN
        || !rest.bytes().all(|b| b.is_ascii_hexdigit())
    {
        return "****".into();
    }
    format!("{brand}_{}…", &rest[..SHOWN])
}
