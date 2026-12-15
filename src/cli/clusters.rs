//! norkeel clusters: list, get, create, upgrade, delete.

use std::time::Duration;

use clap::Subcommand;
use reqwest::Method;
use serde_json::Value;

use super::catalog::Target;
use super::{App, Obj, WaitArgs, raw_list, rfc3339};
use crate::duration::GoDuration;
use crate::err;
use crate::error::Result;
use crate::models::{
    Cluster, CreateClusterRequest, MACHINE_READY, Machine, NodePool, UpgradeRequest,
    UpgradeResponse, cluster_status,
};
use crate::output::Table;

const CREATE_ABOUT: &str = "Create a cluster. It is private unless --public-endpoint is given: a
private cluster has no public address and is reached with
norkeel kubeconfig <name>, through the Norkeel API.

--public-endpoint publishes the apiserver on a public IPv4 and DNS name,
billed monthly at the public_ip rate shown in the Bridge. It cannot be
changed after create.

--plan bills the cluster from a package (dev, starter, growth, scale);
without it the cluster is billed per resource. It cannot be changed
after create either.

See regions with  norkeel regions  and versions with  norkeel versions.";

const UPGRADE_ABOUT: &str =
    "Upgrade a cluster's Kubernetes version. The target is a patch on the same
minor, or exactly the next minor (1.33 → 1.34, not 1.35). Node pools roll
after the control plane.";

const DELETE_ABOUT: &str =
    "Delete a cluster, its node pools, volumes and load balancers. This cannot
be undone. On a terminal you are asked to type the cluster's name; in a
script pass --yes.";

#[derive(Subcommand, Debug)]
pub enum ClustersCmd {
    /// List clusters
    List {
        /// only clusters in this status (provisioning, running, upgrading, degraded, failed, deleting)
        #[arg(long, default_value = "", hide_default_value = true)]
        status: String,
    },
    /// Show a cluster, by name or id
    Get { cluster: String },
    /// Create a cluster
    #[command(long_about = CREATE_ABOUT, mut_arg("wait", |a| a.help("wait until the cluster is running")))]
    Create {
        name: String,
        /// region id (see `norkeel regions`)
        #[arg(long, required = true)]
        region: String,
        /// Kubernetes version, e.g. 1.33 (see `norkeel versions`)
        #[arg(long, required = true)]
        version: String,
        /// package to bill from: dev, starter, growth or scale (default: per resource)
        #[arg(long, default_value = "", hide_default_value = true)]
        plan: String,
        /// publish the apiserver on a public address (billed; immutable)
        #[arg(long)]
        public_endpoint: bool,
        #[command(flatten)]
        wait: WaitArgs,
    },
    /// Upgrade a cluster to the next patch or minor version
    #[command(
        long_about = UPGRADE_ABOUT,
        mut_arg("wait", |a| a.help("wait until the control plane and every node run the new version"))
    )]
    Upgrade {
        cluster: String,
        /// target version, e.g. 1.34 (see `norkeel versions`)
        #[arg(long, required = true, value_name = "VERSION")]
        to: String,
        #[command(flatten)]
        wait: WaitArgs,
    },
    /// Delete a cluster and everything on it
    #[command(long_about = DELETE_ABOUT, mut_arg("wait", |a| a.help("wait until the cluster is gone")))]
    Delete {
        cluster: String,
        /// do not ask for confirmation
        #[arg(short, long)]
        yes: bool,
        #[command(flatten)]
        wait: WaitArgs,
    },
}

fn endpoint_kind(c: &Cluster) -> &'static str {
    if c.is_public() { "public" } else { "private" }
}

fn cluster_table(cs: &[Obj<Cluster>]) -> Table {
    let mut t = Table::new(&[
        "ID", "NAME", "REGION", "VERSION", "STATUS", "ENDPOINT", "PLAN",
    ]);
    for c in cs {
        let c = &c.v;
        let plan = c
            .plan_slug
            .clone()
            .filter(|p| !p.is_empty())
            .unwrap_or_else(|| "custom".into());
        t.row(vec![
            c.id.to_string(),
            c.name.clone(),
            c.region.clone(),
            c.k8s_version.clone(),
            c.status.clone(),
            endpoint_kind(c).into(),
            plan,
        ]);
    }
    t
}

fn cluster_fields(c: &Cluster) -> Vec<(String, String)> {
    let plan = c
        .plan_slug
        .clone()
        .filter(|p| !p.is_empty())
        .unwrap_or_else(|| "custom (billed per resource)".into());
    let mut p: Vec<(String, String)> = vec![
        ("ID".into(), c.id.to_string()),
        ("Name".into(), c.name.clone()),
        ("Region".into(), c.region.clone()),
        ("Version".into(), c.k8s_version.clone()),
        ("Status".into(), c.status.clone()),
    ];
    if let Some(m) = c.status_message.as_deref().filter(|m| !m.is_empty()) {
        p.push(("Status message".into(), m.into()));
    }
    p.extend([
        ("API endpoint".into(), endpoint_kind(c).into()),
        ("Server".into(), c.endpoint.clone().unwrap_or_default()),
        ("Plan".into(), plan),
        ("Created".into(), rfc3339(&c.created_at)),
    ]);
    p
}

/// Whether an observed version ("v1.34.2" or "1.34.2") is the target, given
/// as a minor ("1.34") or a full version.
pub fn version_reached(observed: &str, target: &str) -> bool {
    let observed = observed.strip_prefix('v').unwrap_or(observed);
    !observed.is_empty() && (observed == target || observed.starts_with(&format!("{target}.")))
}

impl App {
    fn print_cluster(&self, c: &Obj<Cluster>) -> Result<()> {
        self.print_object(&c.raw, || cluster_fields(&c.v))
    }

    pub(super) async fn clusters(&self, cmd: ClustersCmd) -> Result<()> {
        match cmd {
            ClustersCmd::List { status } => {
                let cs = self
                    .list_clusters(Some(&status).filter(|s| !s.is_empty()).map(|s| s.as_str()))
                    .await?;
                self.print(&raw_list(&cs), &cluster_table(&cs))
            }
            ClustersCmd::Get { cluster } => {
                let t = self.resolve_cluster(&cluster).await?;
                self.print_cluster(&t.cluster)
            }
            ClustersCmd::Create {
                name,
                region,
                version,
                plan,
                public_endpoint,
                wait,
            } => {
                wait.check()?;
                let (c, org) = self.scope().await?;
                let body = CreateClusterRequest {
                    name,
                    region,
                    k8s_version: version,
                    plan: Some(plan).filter(|p| !p.is_empty()),
                    public_endpoint: public_endpoint.then_some(true),
                };
                let mut cl: Obj<Cluster> = Obj::new(
                    c.write(Method::POST, &format!("{org}/clusters"), &body, &[202])
                        .await?,
                )?;
                self.eprintln(format_args!(
                    "Cluster {} accepted (id {}).",
                    cl.v.name, cl.v.id
                ));
                if wait.wait {
                    let t = Target {
                        c,
                        path: format!("{org}/clusters/{}", cl.v.id),
                        cluster: cl,
                    };
                    cl = self.wait_cluster(&t, wait.timeout(), "").await?;
                }
                self.print_cluster(&cl)
            }
            ClustersCmd::Upgrade { cluster, to, wait } => {
                wait.check()?;
                let mut t = self.resolve_cluster(&cluster).await?;
                let r =
                    t.c.write(
                        Method::POST,
                        &format!("{}/upgrade", t.path),
                        &UpgradeRequest {
                            target_version: to.clone(),
                        },
                        &[202],
                    )
                    .await?;
                let r: UpgradeResponse = crate::api::decode(&r)?;
                if let Some(c) = r.cluster.filter(|c| !c.is_null()) {
                    t.cluster = Obj::new(c)?;
                }
                self.eprintln(format_args!(
                    "Upgrade of {} to {to} accepted.",
                    t.cluster.v.name
                ));
                if let Some(e) = r.workers_error.filter(|e| !e.is_empty()) {
                    self.eprintln(format_args!(
                        "Warning: some node pools were not updated yet: {e}"
                    ));
                }
                if wait.wait {
                    // One deadline for both halves: --timeout bounds the whole wait.
                    let deadline = tokio::time::Instant::now() + wait.timeout();
                    t.cluster = self.wait_cluster(&t, wait.timeout(), &to).await?;
                    // What is left of --timeout, rounded so a give-up message
                    // reads "after 12m3s" rather than a nanosecond remainder.
                    // None left means the control plane took all of it.
                    let left = GoDuration::from_std(
                        deadline.saturating_duration_since(tokio::time::Instant::now()),
                    )
                    .round_ms();
                    let Some(left) = left.to_std() else {
                        return Err(err!(
                            "gave up waiting for nodes of {} after {}: the control plane took all of it; the operation goes on in the background",
                            t.cluster.v.name,
                            wait.timeout
                        ));
                    };
                    self.wait_nodes(&t, left, &to).await?;
                }
                self.print_cluster(&t.cluster)
            }
            ClustersCmd::Delete { cluster, yes, wait } => {
                wait.check()?;
                let t = self.resolve_cluster(&cluster).await?;
                let name = &t.cluster.v.name;
                self.confirm(yes, "cluster", name).await?;
                t.c.delete(&t.path).await?;
                self.eprintln(format_args!("Cluster {name} is being deleted."));
                if !wait.wait {
                    return Ok(());
                }
                self.wait_gone(&format!("cluster {name}"), wait.timeout(), &t.path)
                    .await
            }
        }
    }

    /// Polls until the cluster is running, and with `want_version` set, until
    /// it runs that version: the API flips a cluster to upgrading only once
    /// the operator picks the upgrade up, so right after the request it can
    /// still read running on the old version. A cluster that ends up failed or
    /// degraded is an error.
    async fn wait_cluster(
        &self,
        t: &Target<'_>,
        timeout: Duration,
        want_version: &str,
    ) -> Result<Obj<Cluster>> {
        let mut cl = t.cluster.clone();
        // A patch upgrade asked for as a bare minor ("--to 1.33" on 1.33.2)
        // already matches the version the cluster runs before the upgrade
        // starts: there the target only counts once the cluster has visibly
        // moved.
        let before = cl.v.observed_kubernetes_version.clone().unwrap_or_default();
        let mut saw_change = false;
        let what = format!("cluster {}", cl.v.name);
        self.poll(&what, timeout, async || {
            cl = Obj::new(t.c.get(&t.path, &[]).await?)?;
            let c = &cl.v;
            match c.status.as_str() {
                cluster_status::RUNNING => {
                    let observed = c.observed_kubernetes_version.clone().unwrap_or_default();
                    let reached = version_reached(&observed, want_version)
                        && (saw_change || observed != before);
                    let done = want_version.is_empty()
                        || reached
                        || (c.observed_kubernetes_version.is_none() && saw_change);
                    Ok((c.status.clone(), done))
                }
                cluster_status::FAILED | cluster_status::DEGRADED | cluster_status::DELETING => {
                    Err(err!(
                        "cluster {} is {}: {}",
                        c.name,
                        c.status,
                        c.status_message.clone().unwrap_or_default()
                    ))
                }
                _ => {
                    saw_change = true;
                    Ok((c.status.clone(), false))
                }
            }
        })
        .await?;
        Ok(cl)
    }

    /// Polls until every node of the cluster's running pools is Ready on the
    /// version the control plane reached: the nodes roll after it. A machine
    /// list the API could not read from Kubernetes (502, or 503/504 from a
    /// backend or gateway) is retried on the next poll rather than ending the
    /// wait, and so is a pool that went away after it was listed (404). A
    /// cluster that fails or is being deleted ends the wait, as in
    /// wait_cluster.
    async fn wait_nodes(&self, t: &Target<'_>, timeout: Duration, to: &str) -> Result<()> {
        // The control plane's exact version, so a patch asked for as a bare
        // minor is not taken as done while the nodes run the old patch.
        let observed = t
            .cluster
            .v
            .observed_kubernetes_version
            .clone()
            .unwrap_or_default();
        let observed = observed.strip_prefix('v').unwrap_or(&observed);
        let want = if observed.is_empty() { to } else { observed };
        let what = format!("nodes of {}", t.cluster.v.name);
        self.poll(&what, timeout, async || {
            let cl: Cluster = crate::api::decode(&t.c.get(&t.path, &[]).await?)?;
            // A deleting cluster's pools all read deleting and are skipped,
            // which would count as 0/0 nodes done.
            if cl.status == cluster_status::FAILED || cl.status == cluster_status::DELETING {
                return Err(err!(
                    "cluster {} is {}: {}",
                    cl.name,
                    cl.status,
                    cl.status_message.unwrap_or_default()
                ));
            }
            let pools: Vec<NodePool> = self.list_pools(t).await?.into_iter().map(|p| p.v).collect();
            let (mut total, mut done) = (0, 0);
            for p in pools {
                // A suspended pool runs no nodes, and a deleting one goes away.
                if p.suspended_at.is_some() || p.status == crate::models::pool_status::DELETING {
                    continue;
                }
                let ms = match t
                    .c
                    .get(&format!("{}/nodepools/{}/machines", t.path, p.id), &[])
                    .await
                {
                    Ok(v) => v,
                    // The pool went away since it was listed: the next poll
                    // lists the pools again.
                    Err(e) if e.is_not_found() => {
                        return Ok((
                            format!("node pool {} went away, listing again", p.name),
                            false,
                        ));
                    }
                    Err(e) if e.is_status(502) || e.is_status(503) || e.is_status(504) => {
                        return Ok(("machine list unavailable, retrying".into(), false));
                    }
                    Err(e) => return Err(e),
                };
                let items = ms.get("items").cloned().unwrap_or(Value::Array(Vec::new()));
                let ms: Vec<Machine> = if items.is_null() {
                    Vec::new()
                } else {
                    crate::api::decode(&items)?
                };
                for m in ms {
                    total += 1;
                    if m.status == MACHINE_READY && version_reached(&m.k8s_version, want) {
                        done += 1;
                    }
                }
            }
            Ok((
                format!("{done}/{total} nodes ready on the new version"),
                done == total,
            ))
        })
        .await
    }
}
