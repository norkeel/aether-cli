//! norkeel network: show and change a cluster's authorized networks.

use clap::Subcommand;
use reqwest::Method;

use super::{App, Obj};
use crate::err;
use crate::error::Result;
use crate::models::{ClusterNetwork, UpsertClusterNetworkRequest};
use crate::netlist::{self, ALL_IPV4, ALL_IPV6};

pub const LONG_ABOUT: &str =
    "A cluster's authorized networks are the source addresses (CIDRs) allowed
to reach its Kubernetes API, on the public endpoint and through the Norkeel
API. An empty list accepts every address; credentials still apply. A
change takes effect within about half a minute.

A bare address is taken as a single host (/32 or /128). The API matches
IPv4 clients against IPv4 networks, so allow and set read an IPv4-mapped
IPv6 form (::ffff:10.0.0.1, ::ffff:10.0.0.0/120) as the IPv4 network it
spells (10.0.0.1/32, 10.0.0.0/24), and refuse a mapped prefix of /96 or
shorter. remove takes an entry as  show  lists it: removing 10.0.0.1 also
drops a stored ::ffff:10.0.0.1, while removing ::ffff:10.0.0.1 drops only
that entry; an entry stored in a form that is no CIDR is removed by its text,
ignoring surrounding spaces. A stored entry the API now refuses but that reads
as a network (a bare address, surrounding spaces) is rewritten in CIDR form by
any allow, remove or set that writes the list. 0.0.0.0, :: and any network inside 0.0.0.0/8 are
refused by allow and set: they match no client. So is an IPv4-compatible
address (::10.0.0.1): give the IPv4 form.

Without --allow-any, allow and set refuse a change that opens the API to
every IPv4 or IPv6 address the cluster does not already admit: adding
0.0.0.0/0 or ::/0, or networks that together cover a whole family
(0.0.0.0/1 and 128.0.0.0/1). They warn about any other IPv4 network shorter
than /8 or IPv6 network shorter than /16.";

const ALLOW_ABOUT: &str = "Add networks to a cluster's authorized networks. On a cluster that
accepts every address today, this restricts it to the networks given.";

const SET_ABOUT: &str = "Replace a cluster's authorized networks with the list given. With no
networks and --allow-any, the API accepts every address. 0.0.0.0/0, ::/0 and
networks that together cover a whole family need --allow-any too, unless the
cluster already admits every address of that family.";

#[derive(Subcommand, Debug)]
pub enum NetworkCmd {
    /// Show a cluster's authorized networks
    Show { cluster: String },
    /// Add networks to a cluster's authorized networks
    #[command(long_about = ALLOW_ABOUT)]
    Allow {
        cluster: String,
        #[arg(required = true)]
        cidr: Vec<String>,
        /// allow 0.0.0.0/0, ::/0 or networks that together cover a family, which open the API to every IPv4 or IPv6 address
        #[arg(long)]
        allow_any: bool,
    },
    /// Remove networks from a cluster's authorized networks
    #[command(visible_alias = "deny")]
    Remove {
        cluster: String,
        #[arg(required = true)]
        cidr: Vec<String>,
        /// allow removing the last network, which opens the API to every address
        #[arg(long)]
        allow_any: bool,
    },
    /// Replace a cluster's authorized networks
    #[command(long_about = SET_ABOUT)]
    Set {
        cluster: String,
        cidr: Vec<String>,
        /// allow no networks, 0.0.0.0/0, ::/0 or networks that together cover a family, which open the API to every address
        #[arg(long)]
        allow_any: bool,
    },
}

fn network_fields(n: &ClusterNetwork) -> Vec<(String, String)> {
    let allowed = if n.authorized_cidrs.is_empty() {
        "any address (no restriction)".to_string()
    } else {
        n.authorized_cidrs.join(", ")
    };
    let mut p = vec![
        ("Cluster".to_string(), n.cluster_id.to_string()),
        ("Authorized networks".into(), allowed),
    ];
    if let Some(rl) = &n.api_server_rate_limit {
        p.push((
            "Rate limit".into(),
            format!(
                "{} connections/s, burst {}",
                rl.max_connections_per_second, rl.burst
            ),
        ));
    }
    p
}

impl App {
    fn print_network(&self, n: &Obj<ClusterNetwork>) -> Result<()> {
        self.print_object(&n.raw, || network_fields(&n.v))
    }

    pub(super) async fn network(&self, cmd: NetworkCmd) -> Result<()> {
        match cmd {
            NetworkCmd::Show { cluster } => {
                let t = self.resolve_cluster(&cluster).await?;
                let n = Obj::new(t.c.get(&format!("{}/network", t.path), &[]).await?)?;
                self.print_network(&n)
            }
            NetworkCmd::Allow {
                cluster,
                cidr,
                allow_any,
            } => {
                let add = netlist::normalize_cidrs(&cidr)?;
                self.update_network(&cluster, allow_any, |cur| Ok(netlist::allow(cur, &add)))
                    .await
            }
            NetworkCmd::Remove {
                cluster,
                cidr,
                allow_any,
            } => {
                self.update_network(&cluster, allow_any, |cur| {
                    netlist::remove(cur, &cidr).map_err(Into::into)
                })
                .await
            }
            NetworkCmd::Set {
                cluster,
                cidr,
                allow_any,
            } => {
                let set = netlist::normalize_cidrs(&cidr)?;
                if set.is_empty() && !allow_any {
                    return Err(
                        "give at least one network, or --allow-any to accept every address".into(),
                    );
                }
                self.update_network(&cluster, allow_any, |_| Ok(set)).await
            }
        }
    }

    /// Reads the cluster's network settings, lets `edit` change the CIDR
    /// list, and writes the result back with the rate limit untouched.
    async fn update_network(
        &self,
        r: &str,
        allow_any: bool,
        edit: impl FnOnce(Vec<String>) -> Result<Vec<String>>,
    ) -> Result<()> {
        let t = self.resolve_cluster(r).await?;
        let path = format!("{}/network", t.path);
        let cur: Obj<ClusterNetwork> = Obj::new(t.c.get(&path, &[]).await?)?;
        let stored = &cur.v.authorized_cidrs;
        let (work, repaired) = netlist::repair_stored(stored);
        let next = edit(work)?;
        let mut add = netlist::added(stored, &next);
        let why = netlist::opens_to_all(stored, &next);
        if !why.is_empty() && !allow_any {
            return Err(err!(
                "this change to cluster {} {why}; pass --allow-any if that is what you want",
                t.cluster.v.name
            ));
        }
        // A list holding an entry to repair is written even when it means the
        // same networks: the repair is the change.
        let mut same = repaired.is_empty() && netlist::same_cidr_set(&next, stored);
        if !same && next.iter().any(|c| netlist::api_rejects(c)) {
            // next keeps a stored entry the API refuses and no repair fixes,
            // so any write fails: one that would only repair or de-duplicate
            // the list must not turn a no-op into that failure.
            same = netlist::same_networks(&next, stored);
        }
        if same {
            self.eprintln("No change.");
            return self.print_network(&cur);
        }
        if !why.is_empty() {
            // Opening a whole family was confirmed with --allow-any: warning
            // about that family's parts would only repeat it. Networks of a
            // family the change does not open are still warned about.
            let (cur_p, next_p) = (netlist::prefixes(stored), netlist::prefixes(&next));
            add.retain(|p| {
                !netlist::opens_family(&cur_p, &next_p, if p.is4() { ALL_IPV4 } else { ALL_IPV6 })
            });
        }
        for w in add.iter().filter_map(netlist::broad_warning) {
            self.eprintln(w);
        }
        let body = UpsertClusterNetworkRequest {
            authorized_cidrs: next.clone(),
            api_server_rate_limit: cur.v.api_server_rate_limit.clone(),
        };
        let n = Obj::new(t.c.write(Method::PUT, &path, &body, &[200]).await?)?;
        // Noted once the write succeeded: a refused write rewrote nothing.
        for (old, new) in &repaired {
            if next.contains(new) {
                self.eprintln(format_args!(
                    "Note: rewrote the stored entry {old:?} as {new}, the form the API accepts."
                ));
            }
        }
        self.print_network(&n)
    }
}
