//! norkeel nodepools: list, get, create, scale, delete.

use std::collections::BTreeMap;
use std::time::Duration;

use clap::{Args, Subcommand};
use reqwest::Method;

use super::catalog::Target;
use super::{App, Obj, WaitArgs, raw_list, rfc3339};
use crate::err;
use crate::error::{Error, Result};
use crate::models::{CreateNodePoolRequest, NodePool, NodeTaint, PoolSizing, pool_status};
use crate::output::Table;

const CREATE_ABOUT: &str = "Add a node pool. Each node gets --vcpus, --memory (GB) and --disk (GB).

A fixed pool runs --nodes nodes. Give --min-nodes and/or --max-nodes to
let the autoscaler move between them (a missing bound defaults to
--nodes); --nodes is where it starts, by default 1 moved into the range.
--min-nodes 0 lets the pool scale down to no nodes.

Labels and taints are applied when nodes join; taints cannot be changed
later:  --label tier=web  --taint dedicated=gpu:NoSchedule";

const SCALE_ABOUT: &str = "Change how many nodes a pool runs. --nodes alone on a fixed pool resizes
it. --min-nodes/--max-nodes set the autoscaling range: a fixed pool given a
range starts autoscaling, and a range with min equal to max makes the pool
fixed again. The result must satisfy min <= nodes <= max; without --nodes
the desired count moves into the new range.";

#[derive(Args, Debug)]
pub struct NodepoolsArgs {
    /// the cluster, by name or id (required)
    #[arg(short = 'c', long, global = true)]
    cluster: Option<String>,
    #[command(subcommand)]
    cmd: PoolsCmd,
}

#[derive(Subcommand, Debug)]
enum PoolsCmd {
    /// List a cluster's node pools
    List,
    /// Show a node pool, by name or id
    Get { pool: String },
    /// Add a node pool to a cluster
    #[command(long_about = CREATE_ABOUT, mut_arg("wait", |a| a.help("wait until the pool runs its nodes")))]
    Create {
        name: String,
        /// vCPUs per node
        #[arg(long, required = true)]
        vcpus: i64,
        /// memory per node, in GB
        #[arg(long, required = true)]
        memory: i64,
        /// disk per node, in GB
        #[arg(long, required = true)]
        disk: i64,
        /// number of nodes [default: 1]
        #[arg(long)]
        nodes: Option<i64>,
        /// autoscaling minimum (default --nodes)
        #[arg(long)]
        min_nodes: Option<i64>,
        /// autoscaling maximum (default --nodes)
        #[arg(long)]
        max_nodes: Option<i64>,
        /// node label key=value (repeatable)
        #[arg(long = "label", value_name = "KEY=VALUE")]
        labels: Vec<String>,
        /// node taint key[=value]:Effect (repeatable)
        #[arg(long = "taint", value_name = "KEY[=VALUE]:EFFECT")]
        taints: Vec<String>,
        #[command(flatten)]
        wait: WaitArgs,
    },
    /// Change a node pool's node count or autoscaling range
    #[command(
        long_about = SCALE_ABOUT,
        group = clap::ArgGroup::new("count").required(true).multiple(true).args(["nodes", "min_nodes", "max_nodes"]),
        mut_arg("wait", |a| a.help("wait until the pool runs its nodes")),
    )]
    Scale {
        pool: String,
        /// desired number of nodes
        #[arg(long)]
        nodes: Option<i64>,
        /// autoscaling minimum
        #[arg(long)]
        min_nodes: Option<i64>,
        /// autoscaling maximum
        #[arg(long)]
        max_nodes: Option<i64>,
        #[command(flatten)]
        wait: WaitArgs,
    },
    /// Delete a node pool and its nodes
    #[command(mut_arg("wait", |a| a.help("wait until the pool is gone")))]
    Delete {
        pool: String,
        /// do not ask for confirmation
        #[arg(short, long)]
        yes: bool,
        #[command(flatten)]
        wait: WaitArgs,
    },
}

/// A resolved node pool and the cluster it belongs to.
struct PoolRef<'a> {
    t: Target<'a>,
    pool: Obj<NodePool>,
}

impl PoolRef<'_> {
    fn path(&self) -> String {
        format!("{}/nodepools/{}", self.t.path, self.pool.v.id)
    }
}

fn pool_table(ps: &[Obj<NodePool>]) -> Table {
    let mut t = Table::new(&["ID", "NAME", "SIZE", "NODES", "MIN", "MAX", "STATUS"]);
    for p in ps {
        let p = &p.v;
        let (lo, hi, auto) = pool_bounds(p);
        let mut nodes = p.current_nodes.to_string();
        if !auto {
            nodes += &format!("/{}", p.desired_nodes);
        }
        t.row(vec![
            p.id.to_string(),
            p.name.clone(),
            pool_size(p),
            nodes,
            lo.to_string(),
            hi.to_string(),
            pool_status_text(p),
        ]);
    }
    t
}

fn pool_size(p: &NodePool) -> String {
    format!(
        "{} vCPU, {} GB, {} GB disk",
        p.vcpus, p.memory_gb, p.disk_gb
    )
}

fn pool_status_text(p: &NodePool) -> String {
    if p.suspended_at.is_some() {
        format!("{} (suspended: unpaid invoice)", p.status)
    } else {
        p.status.clone()
    }
}

/// Explains a pool suspended for an unpaid invoice: it runs no nodes and
/// cannot be changed until the invoice is paid.
fn pool_suspended_err(p: &NodePool) -> Error {
    err!(
        "node pool {} is suspended for an unpaid invoice since {}: it runs no nodes and cannot be changed until the invoice is paid in the Bridge",
        p.name,
        rfc3339(p.suspended_at.as_deref().unwrap_or_default())
    )
}

fn pool_fields(p: &NodePool) -> Vec<(String, String)> {
    let (lo, hi, auto) = pool_bounds(p);
    let nodes = if auto {
        // desired_nodes is only where it started: the autoscaler moves the
        // pool without changing it.
        format!(
            "{} running (autoscaling, min {lo}, max {hi})",
            p.current_nodes
        )
    } else {
        format!(
            "{} running, {} desired (fixed)",
            p.current_nodes, p.desired_nodes
        )
    };
    let mut pairs: Vec<(String, String)> = vec![
        ("ID".into(), p.id.to_string()),
        ("Name".into(), p.name.clone()),
        ("Size".into(), pool_size(p)),
        ("Nodes".into(), nodes),
        ("Status".into(), pool_status_text(p)),
    ];
    if let Some(m) = p.status_message.as_deref().filter(|m| !m.is_empty()) {
        pairs.push(("Status message".into(), m.into()));
    }
    if let Some(ls) = p.node_labels.as_ref().filter(|l| !l.is_empty()) {
        let ls: Vec<String> = ls.iter().map(|(k, v)| format!("{k}={v}")).collect();
        pairs.push(("Labels".into(), ls.join(", ")));
    }
    if let Some(ts) = p.node_taints.as_ref().filter(|t| !t.is_empty()) {
        let ts: Vec<String> = ts.iter().map(format_taint).collect();
        pairs.push(("Taints".into(), ts.join(", ")));
    }
    pairs
}

/// Turns key=value flags into a map.
pub fn parse_labels(input: &[String]) -> Result<BTreeMap<String, String>> {
    let mut m = BTreeMap::new();
    for s in input {
        match s.split_once('=') {
            Some((k, v)) if !k.is_empty() => {
                m.insert(k.to_string(), v.to_string());
            }
            _ => return Err(err!("--label {s:?}: want key=value")),
        }
    }
    Ok(m)
}

/// Reads key[=value]:Effect, the kubectl taint syntax.
pub fn parse_taint(s: &str) -> Result<NodeTaint> {
    let Some((kv, effect)) = s.rsplit_once(':') else {
        return Err(err!("--taint {s:?}: want key[=value]:Effect"));
    };
    if !matches!(effect, "NoSchedule" | "PreferNoSchedule" | "NoExecute") {
        return Err(err!(
            "--taint {s:?}: the effect must be NoSchedule, PreferNoSchedule or NoExecute"
        ));
    }
    let (k, v) = match kv.split_once('=') {
        Some((k, v)) => (k, Some(v.to_string())),
        None => (kv, None),
    };
    if k.is_empty() {
        return Err(err!("--taint {s:?}: the key is empty"));
    }
    Ok(NodeTaint {
        key: k.to_string(),
        value: v,
        effect: effect.to_string(),
    })
}

pub fn parse_taints(input: &[String]) -> Result<Vec<NodeTaint>> {
    input.iter().map(|s| parse_taint(s)).collect()
}

fn format_taint(t: &NodeTaint) -> String {
    match &t.value {
        Some(v) => format!("{}={v}:{}", t.key, t.effect),
        None => format!("{}:{}", t.key, t.effect),
    }
}

/// The node range a pool runs in, derived as the API derives it
/// (model.NodePool.DeriveNodeBounds). A pool autoscales only when its CPU or
/// memory budget has a maximum above its minimum; the range then comes from
/// the budget and the node size. min_nodes/max_nodes are stored next to it
/// but drive nothing, so a pool without a budget runs desired_nodes whatever
/// they say.
pub fn pool_bounds(p: &NodePool) -> (i64, i64, bool) {
    let (min_v, max_v) = (p.min_vcpus.unwrap_or(0), p.max_vcpus.unwrap_or(0));
    let (min_m, max_m) = (p.min_memory_gb.unwrap_or(0), p.max_memory_gb.unwrap_or(0));
    if (max_v <= min_v && max_m <= min_m) || p.vcpus <= 0 || p.memory_gb <= 0 {
        return (p.desired_nodes, p.desired_nodes, false);
    }
    let lo = ceil_div(min_v, p.vcpus).max(ceil_div(min_m, p.memory_gb));
    let hi = lo.max((max_v / p.vcpus).min(max_m / p.memory_gb));
    (lo, hi, true)
}

fn ceil_div(a: i64, b: i64) -> i64 {
    (a + b - 1) / b
}

/// The CPU/memory budget on which the API autoscales a pool of this node
/// size between lo and hi nodes, as the Bridge sends it. lo == hi gives
/// explicit zeros: no budget, a fixed pool. An update that clears a stored
/// budget must send the zeros, because an omitted field keeps it; with no
/// budget stored, callers leave them out (the schema wants max_vcpus and
/// max_memory_gb at 1 or more).
pub fn budget_for(vcpus: i64, memory: i64, lo: i64, hi: i64) -> PoolSizing {
    let (a, b, c, d) = if lo == hi {
        (0, 0, 0, 0)
    } else {
        (lo * vcpus, hi * vcpus, lo * memory, hi * memory)
    };
    PoolSizing {
        min_vcpus: Some(a),
        max_vcpus: Some(b),
        min_memory_gb: Some(c),
        max_memory_gb: Some(d),
        ..Default::default()
    }
}

/// Whether a pool stores a CPU/memory budget, which an update must send
/// zeros to clear.
fn has_budget(p: &NodePool) -> bool {
    [p.min_vcpus, p.max_vcpus, p.min_memory_gb, p.max_memory_gb]
        .iter()
        .any(|v| v.unwrap_or(0) != 0)
}

/// n with the right noun: "1 node", "3 nodes".
fn count_nodes(n: i64) -> String {
    if n == 1 {
        "1 node".into()
    } else {
        format!("{n} nodes")
    }
}

/// Overlays --min-nodes/--max-nodes on the range lo..hi and returns the new
/// range and the desired count, which moves into the range unless --nodes
/// gave it.
pub fn node_range(
    lo: i64,
    hi: i64,
    des: i64,
    nodes_given: bool,
    min: Option<i64>,
    max: Option<i64>,
) -> Result<(i64, i64, i64)> {
    let lo = min.unwrap_or(lo);
    let hi = max.unwrap_or(hi);
    if lo > hi {
        if min.is_some() && max.is_some() {
            return Err(err!("the minimum {lo} is above the maximum {hi}"));
        }
        return Err(err!(
            "the minimum {lo} is above the maximum {hi} (a bound not given is --nodes, or the pool's current one)"
        ));
    }
    let des = if nodes_given {
        des
    } else {
        des.max(lo).min(hi)
    };
    Ok((lo, hi, des))
}

impl App {
    pub(super) async fn list_pools(&self, t: &Target<'_>) -> Result<Vec<Obj<NodePool>>> {
        Obj::all(t.c.list(&format!("{}/nodepools", t.path), &[]).await?)
    }

    /// Finds a pool of the cluster by id or by name (pool names are unique
    /// within a cluster).
    async fn resolve_pool(&self, cluster: &str, r: &str) -> Result<PoolRef<'_>> {
        let t = self.resolve_cluster(cluster).await?;
        let pools = self.list_pools(&t).await?;
        match pools
            .into_iter()
            .find(|p| p.v.name == r || p.v.id.to_string() == r)
        {
            Some(pool) => Ok(PoolRef { t, pool }),
            None => {
                let name = &t.cluster.v.name;
                Err(err!(
                    "cluster {name} has no node pool {r:?}; see `norkeel nodepools list -c {name}`"
                ))
            }
        }
    }

    fn print_pool(&self, p: &Obj<NodePool>) -> Result<()> {
        self.print_object(&p.raw, || pool_fields(&p.v))
    }

    pub(super) async fn nodepools(&self, a: NodepoolsArgs) -> Result<()> {
        let Some(cluster) = a.cluster.filter(|c| !c.is_empty()) else {
            return Err("required flag(s) \"cluster\" not set".into());
        };
        match a.cmd {
            PoolsCmd::List => {
                let t = self.resolve_cluster(&cluster).await?;
                let ps = self.list_pools(&t).await?;
                self.print(&raw_list(&ps), &pool_table(&ps))
            }
            PoolsCmd::Get { pool } => {
                let p = self.resolve_pool(&cluster, &pool).await?;
                self.print_pool(&p.pool)
            }
            PoolsCmd::Create {
                name,
                vcpus,
                memory,
                disk,
                nodes,
                min_nodes,
                max_nodes,
                labels,
                taints,
                wait,
            } => {
                let wait = wait.timeout()?;
                let t = self.resolve_cluster(&cluster).await?;
                let mut body = CreateNodePoolRequest {
                    name,
                    vcpus,
                    memory_gb: memory,
                    disk_gb: disk,
                    ..Default::default()
                };
                let n = nodes.unwrap_or(1);
                if min_nodes.is_some() || max_nodes.is_some() {
                    let (lo, hi, des) = node_range(n, n, n, nodes.is_some(), min_nodes, max_nodes)?;
                    // A new pool has no budget to clear: min == max needs none.
                    if lo != hi {
                        body.sizing = budget_for(vcpus, memory, lo, hi);
                    }
                    (
                        body.sizing.min_nodes,
                        body.sizing.desired_nodes,
                        body.sizing.max_nodes,
                    ) = (Some(lo), Some(des), Some(hi));
                } else if nodes.is_some() {
                    body.sizing.desired_nodes = Some(n);
                }
                if !labels.is_empty() {
                    body.node_labels = Some(parse_labels(&labels)?);
                }
                if !taints.is_empty() {
                    body.node_taints = Some(parse_taints(&taints)?);
                }
                let raw =
                    t.c.write(
                        Method::POST,
                        &format!("{}/nodepools", t.path),
                        &body,
                        &[202],
                    )
                    .await?;
                let mut p = PoolRef {
                    pool: Obj::new(raw)?,
                    t,
                };
                self.eprintln(format_args!(
                    "Node pool {} accepted on cluster {}.",
                    p.pool.v.name, p.t.cluster.v.name
                ));
                if let Some(timeout) = wait {
                    p.pool = self.wait_pool(&p, timeout).await?;
                }
                self.print_pool(&p.pool)
            }
            PoolsCmd::Scale {
                pool,
                nodes,
                min_nodes,
                max_nodes,
                wait,
            } => {
                let wait = wait.timeout()?;
                let mut p = self.resolve_pool(&cluster, &pool).await?;
                let cur = &p.pool.v;
                if cur.suspended_at.is_some() {
                    return Err(pool_suspended_err(cur));
                }
                let ranged = min_nodes.is_some() || max_nodes.is_some();
                let (mut lo, mut hi, auto) = pool_bounds(cur);
                let mut des = cur.desired_nodes;
                if let Some(n) = nodes {
                    des = n;
                    if auto && !ranged {
                        self.eprintln(format_args!(
                            "Node pool {} autoscales: the autoscaler sets its node count between {lo} and {hi}, and --nodes only changes the count it started at. Change the range with --min-nodes/--max-nodes.",
                            cur.name
                        ));
                    }
                    // A fixed pool's range moves with the count: alone it
                    // stays fixed, next to a bound the range widens to take
                    // the count in, or the API rejects it as outside min..max.
                    if !auto {
                        (lo, hi) = if ranged {
                            (lo.min(n), hi.max(n))
                        } else {
                            (n, n)
                        };
                    }
                }
                let (lo, hi, des) = node_range(lo, hi, des, nodes.is_some(), min_nodes, max_nodes)?;
                // All three counts and the budget, as the Bridge sends them:
                // the budget decides whether the pool autoscales, the counts
                // keep the stored range in step with it. A count alone leaves
                // an autoscaling pool's stored budget as it is (rebuilt from
                // the node range it could round, or turn the pool fixed), and
                // the zeros of min == max go only to clear a stored budget.
                let mut body = PoolSizing::default();
                if (ranged || !auto) && (lo != hi || has_budget(cur)) {
                    body = budget_for(cur.vcpus, cur.memory_gb, lo, hi);
                }
                (body.min_nodes, body.desired_nodes, body.max_nodes) =
                    (Some(lo), Some(des), Some(hi));
                p.pool = Obj::new(p.t.c.write(Method::PUT, &p.path(), &body, &[200]).await?)?;
                if let Some(timeout) = wait {
                    p.pool = self.wait_pool(&p, timeout).await?;
                }
                self.print_pool(&p.pool)
            }
            PoolsCmd::Delete { pool, yes, wait } => {
                let wait = wait.timeout()?;
                let p = self.resolve_pool(&cluster, &pool).await?;
                let name = &p.pool.v.name;
                self.confirm_delete(yes, "node pool", name).await?;
                p.t.c.delete(&p.path()).await?;
                self.eprintln(format_args!("Node pool {name} is being deleted."));
                let Some(timeout) = wait else {
                    return Ok(());
                };
                self.wait_gone(&format!("node pool {name}"), timeout, &p.path())
                    .await
            }
        }
    }

    /// Polls until the pool has settled: running, at its desired count when
    /// fixed (the reads right after a scale still say running with the old
    /// count) or at least its minimum when autoscaling. degraded is not
    /// terminal.
    async fn wait_pool(&self, p: &PoolRef<'_>, timeout: Duration) -> Result<Obj<NodePool>> {
        let mut pool = p.pool.clone();
        let path = p.path();
        let what = format!("node pool {}", pool.v.name);
        self.poll(&what, timeout, async || {
            pool = Obj::new(p.t.c.get(&path, &[]).await?)?;
            let v = &pool.v;
            // A pool suspended for an unpaid invoice runs no nodes until the
            // invoice is paid: waiting for it would only run into the timeout.
            if v.suspended_at.is_some() {
                return Err(pool_suspended_err(v));
            }
            let (lo, hi, auto) = pool_bounds(v);
            let mut status = if auto {
                format!(
                    "{}, {} (min {lo}, max {hi})",
                    v.status,
                    count_nodes(v.current_nodes)
                )
            } else {
                format!(
                    "{}, {}/{} nodes",
                    v.status, v.current_nodes, v.desired_nodes
                )
            };
            match v.status.as_str() {
                pool_status::RUNNING => {
                    let done = if auto {
                        v.current_nodes >= lo
                    } else {
                        v.current_nodes == v.desired_nodes
                    };
                    return Ok((status, done));
                }
                pool_status::DEGRADED => {
                    if let Some(m) = v.status_message.as_deref().filter(|m| !m.is_empty()) {
                        status += &format!(": {m}");
                    }
                }
                pool_status::DELETING => return Err(err!("node pool {} is being deleted", v.name)),
                _ => {}
            }
            Ok((status, false))
        })
        .await?;
        Ok(pool)
    }
}
