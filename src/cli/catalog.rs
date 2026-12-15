//! norkeel orgs, regions and versions, and finding a cluster by name or id.

use clap::Subcommand;
use serde_json::Value;
use uuid::Uuid;

use super::{App, Obj, find_org, raw_list};
use crate::api::Client;
use crate::config::{self, DEFAULT_ENDPOINT};
use crate::err;
use crate::error::Result;
use crate::models::{Cluster, K8sVersionInfo, Region};
use crate::output::Table;

#[derive(Subcommand, Debug)]
pub enum OrgsCmd {
    /// List the organizations the token sees
    List,
    /// Save the default organization for later commands
    Use {
        #[arg(value_name = "ID-OR-SLUG")]
        org: String,
    },
}

/// A resolved cluster plus the client and organization path to call it with.
pub(crate) struct Target<'a> {
    pub c: &'a Client,
    /// `/api/v1/organizations/<org>/clusters/<id>`
    pub path: String,
    pub cluster: Obj<Cluster>,
}

impl App {
    pub(super) async fn orgs(&self, cmd: OrgsCmd) -> Result<()> {
        let orgs = self.list_orgs().await?;
        match cmd {
            OrgsCmd::List => {
                let mut t = Table::new(&["ID", "SLUG", "NAME", "PLAN", "DEFAULT"]);
                for o in &orgs {
                    let o = &o.v;
                    let def = if self.s.organization_id == o.id.to_string()
                        || self.s.organization_id == o.slug
                    {
                        "*"
                    } else {
                        ""
                    };
                    t.row(vec![
                        o.id.to_string(),
                        o.slug.clone(),
                        o.name.clone(),
                        o.plan.clone().unwrap_or_default(),
                        def.into(),
                    ]);
                }
                self.print(&raw_list(&orgs), &t)
            }
            OrgsCmd::Use { org } => {
                let o = &find_org(&orgs, &org)?.v;
                // The saved organization belongs to the saved endpoint (see
                // config::resolve): never pair this endpoint's organization
                // with another endpoint's saved token.
                let mut f = self.file.clone();
                let ep = &self.s.endpoint;
                let saved = if f.endpoint.is_empty() {
                    DEFAULT_ENDPOINT.to_string()
                } else {
                    f.endpoint.clone()
                };
                if !config::same_endpoint(&saved, ep) {
                    if !f.token.is_empty() {
                        return Err(err!(
                            "the saved token is for {saved}, not {ep}; sign in there first with: norkeel --endpoint {ep} auth login"
                        ));
                    }
                    f.endpoint = ep.clone();
                }
                f.organization_id = o.id.to_string();
                config::save(&self.cfg_path, &f)?;
                self.out(format_args!(
                    "Default organization: {} ({})\n",
                    o.name, o.slug
                ))
            }
        }
    }

    /// The items of a public catalog list: no token needed.
    async fn catalog<T: serde::de::DeserializeOwned>(&self, path: &str) -> Result<Vec<Obj<T>>> {
        let mut v = self.api_client()?.get(path, &[]).await?;
        match v.get_mut("items").map(Value::take) {
            Some(Value::Array(items)) => Obj::all(items),
            Some(Value::Null) | None => Ok(Vec::new()),
            Some(_) => Err(err!(
                "the API answered a list for {path} whose items are not a list"
            )),
        }
    }

    pub(super) async fn regions(&self) -> Result<()> {
        let rs: Vec<Obj<Region>> = self.catalog("/api/v1/regions").await?;
        let mut t = Table::new(&["ID", "NAME", "LOCATION", "AVAILABLE"]);
        for r in &rs {
            let r = &r.v;
            t.row(vec![
                r.id.clone(),
                r.name.clone(),
                r.location.clone(),
                yes_no(r.available).into(),
            ]);
        }
        self.print(&raw_list(&rs), &t)
    }

    pub(super) async fn versions(&self) -> Result<()> {
        let vs: Vec<Obj<K8sVersionInfo>> = self.catalog("/api/v1/k8s-versions").await?;
        if vs.is_empty() {
            self.eprintln("No version is offered right now; cluster creation will fail until the list fills. Try again shortly.");
        }
        let mut t = Table::new(&["VERSION", "PATCH", "LABEL"]);
        for v in &vs {
            let v = &v.v;
            t.row(vec![v.version.clone(), v.patch.clone(), v.label.clone()]);
        }
        self.print(&raw_list(&vs), &t)
    }

    /// Finds a cluster by id or by exact name.
    pub(super) async fn resolve_cluster(&self, r: &str) -> Result<Target<'_>> {
        let (c, org) = self.scope().await?;
        if let Ok(id) = Uuid::parse_str(r) {
            let path = format!("{org}/clusters/{id}");
            let cluster = Obj::new(c.get(&path, &[]).await?)?;
            return Ok(Target { c, path, cluster });
        }
        let mut found: Vec<Obj<Cluster>> = self
            .list_clusters(None)
            .await?
            .into_iter()
            .filter(|cl| cl.v.name == r)
            .collect();
        match found.len() {
            1 => {
                let cluster = found.remove(0);
                Ok(Target {
                    c,
                    path: format!("{org}/clusters/{}", cluster.v.id),
                    cluster,
                })
            }
            0 => Err(err!("no cluster named {r:?}; see `norkeel clusters list`")),
            n => Err(err!(
                "{n} clusters are named {r:?}; use the cluster id instead"
            )),
        }
    }

    pub(super) async fn list_clusters(&self, status: Option<&str>) -> Result<Vec<Obj<Cluster>>> {
        let (c, org) = self.scope().await?;
        let q: Vec<(&str, String)> = status
            .map(|s| ("status", s.to_string()))
            .into_iter()
            .collect();
        Obj::all(c.list(&format!("{org}/clusters"), &q).await?)
    }
}

fn yes_no(b: bool) -> &'static str {
    if b { "yes" } else { "no" }
}
