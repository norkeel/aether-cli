//! norkeel kubeconfig: download a cluster's kubeconfig.

use std::path::PathBuf;

use clap::Args;
use reqwest::Method;

use super::App;
use crate::config;
use crate::err;
use crate::error::{Error, Result};

pub const LONG_ABOUT: &str = "Download a kubeconfig for a cluster and print it, or save it with -f.

A private cluster is reached through the Norkeel API: the file points
kubectl at the API and carries a new token pinned to this cluster (it
expires after 90 days by default, and is listed and revocable in the Bridge
under API tokens). Each download mints a new token.

A cluster with a public endpoint gets its admin kubeconfig, which talks to
the cluster directly. Use --via-api to go through the Norkeel API instead.

Either way the cluster's authorized networks apply: see  norkeel network.

  norkeel kubeconfig my-cluster -f ~/.kube/my-cluster.yaml
  KUBECONFIG=~/.kube/my-cluster.yaml kubectl get nodes";

/// The largest kubeconfig the CLI accepts.
const MAX_KUBECONFIG: usize = 1 << 20;

#[derive(Args, Debug)]
pub struct KubeconfigArgs {
    cluster: String,
    /// save to this file (mode 0600) instead of printing
    #[arg(short, long, value_name = "FILE")]
    file: Option<PathBuf>,
    /// go through the Norkeel API even for a public cluster
    #[arg(long)]
    via_api: bool,
}

impl App {
    pub(super) async fn kubeconfig(&self, a: KubeconfigArgs) -> Result<()> {
        let t = self.resolve_cluster(&a.cluster).await?;
        let name = &t.cluster.v.name;
        let which = if a.via_api || !t.cluster.v.is_public() {
            "proxy-kubeconfig"
        } else {
            "kubeconfig"
        };
        // An oversized answer is refused rather than saved truncated.
        let r = match t
            .c
            .send(
                Method::GET,
                &format!("{}/{which}", t.path),
                &[],
                None,
                MAX_KUBECONFIG,
            )
            .await
        {
            Err(Error::TooLarge(n)) => {
                return Err(err!(
                    "the kubeconfig for {name} is larger than {n} bytes; refusing to save it truncated"
                ));
            }
            r => r?,
        };
        r.check(&[200])?;
        if r.body.is_empty() {
            return Err(err!("the API returned an empty kubeconfig for {name}"));
        }
        let id = r.header("x-norkeel-token-id");
        if !id.is_empty() {
            self.eprintln(format_args!(
                "Minted token {id} for this file (revoke it in the Bridge under API tokens)."
            ));
        }
        let Some(file) = a.file.filter(|f| !f.as_os_str().is_empty()) else {
            let mut out = self.io.out.borrow_mut();
            return out
                .write_all(&r.body)
                .map_err(|e| err!("cannot write the output: {e}"));
        };
        config::write_private(&file, &r.body)?;
        let f = file.display();
        self.eprintln(format_args!(
            "Saved {f} (mode 0600). Try: KUBECONFIG={f} kubectl get nodes"
        ));
        Ok(())
    }
}
