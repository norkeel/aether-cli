//! The API objects the CLI reads and the request bodies it sends, as
//! `api/openapi.yaml` describes them. Only the fields the CLI uses are typed:
//! `-o json` and `-o yaml` print the API's own answer, so scripts still see
//! every field. `tests/spec.rs` checks these names against the spec.

use serde::{Deserialize, Serialize};
use uuid::Uuid;

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct Organization {
    pub id: Uuid,
    pub name: String,
    pub slug: String,
    #[serde(default)]
    pub plan: Option<String>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct Region {
    pub id: String,
    pub name: String,
    pub location: String,
    pub available: bool,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct K8sVersionInfo {
    pub version: String,
    pub patch: String,
    pub label: String,
}

pub mod cluster_status {
    pub const PROVISIONING: &str = "provisioning";
    pub const RUNNING: &str = "running";
    pub const UPGRADING: &str = "upgrading";
    pub const DEGRADED: &str = "degraded";
    pub const DELETING: &str = "deleting";
    pub const FAILED: &str = "failed";
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct Cluster {
    pub id: Uuid,
    #[serde(default)]
    pub org_id: Option<Uuid>,
    pub name: String,
    pub region: String,
    pub k8s_version: String,
    pub status: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub status_message: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub endpoint: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub observed_kubernetes_version: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub public_endpoint: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub plan_slug: Option<String>,
    #[serde(default)]
    pub created_at: String,
}

impl Cluster {
    pub fn is_public(&self) -> bool {
        self.public_endpoint == Some(true)
    }
}

pub mod pool_status {
    pub const RUNNING: &str = "running";
    pub const DEGRADED: &str = "degraded";
    pub const DELETING: &str = "deleting";
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct NodeTaint {
    pub key: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub value: Option<String>,
    pub effect: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct NodePool {
    pub id: Uuid,
    #[serde(default)]
    pub cluster_id: Option<Uuid>,
    pub name: String,
    pub vcpus: i64,
    pub memory_gb: i64,
    pub disk_gb: i64,
    #[serde(default)]
    pub min_nodes: i64,
    #[serde(default)]
    pub max_nodes: i64,
    pub desired_nodes: i64,
    pub current_nodes: i64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub min_vcpus: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_vcpus: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub min_memory_gb: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_memory_gb: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub node_labels: Option<std::collections::BTreeMap<String, String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub node_taints: Option<Vec<NodeTaint>>,
    pub status: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub status_message: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub suspended_at: Option<String>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct Machine {
    pub name: String,
    pub status: String,
    pub k8s_version: String,
}

/// A machine's status once its node is Ready.
pub const MACHINE_READY: &str = "Ready";

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct ApiServerRateLimit {
    pub max_connections_per_second: i64,
    pub burst: i64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct ClusterNetwork {
    pub cluster_id: Uuid,
    #[serde(default)]
    pub authorized_cidrs: Vec<String>,
    #[serde(default)]
    pub api_server_rate_limit: Option<ApiServerRateLimit>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct UpgradeResponse {
    #[serde(default)]
    pub cluster: Option<serde_json::Value>,
    #[serde(default)]
    pub workers_error: Option<String>,
}

/// The last rotation of a cluster's admin kubeconfig.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct KubeconfigRotation {
    /// none, rotating or done
    pub state: String,
    #[serde(default)]
    pub requested_at: Option<String>,
}

/// The state of a rotation once the cluster refuses the old kubeconfigs.
pub const ROTATION_DONE: &str = "done";

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct ValidationError {
    pub field: String,
    #[serde(default)]
    pub code: String,
    pub message: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct ErrorBody {
    #[serde(default)]
    pub code: String,
    #[serde(default)]
    pub message: String,
    #[serde(default)]
    pub details: Option<Vec<ValidationError>>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct ErrorResponse {
    pub error: ErrorBody,
}

#[derive(Debug, Clone, Default, Serialize)]
pub struct CreateClusterRequest {
    pub name: String,
    pub region: String,
    pub k8s_version: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub plan: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub public_endpoint: Option<bool>,
}

#[derive(Debug, Clone, Default, Serialize)]
pub struct UpgradeRequest {
    pub target_version: String,
}

/// The node counts and CPU/memory budget a create or update may send. Unset
/// fields stay out of the body: to the API an omitted field keeps its value.
#[derive(Debug, Clone, Default, Serialize, PartialEq)]
pub struct PoolSizing {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub min_nodes: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub max_nodes: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub desired_nodes: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub min_vcpus: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub max_vcpus: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub min_memory_gb: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub max_memory_gb: Option<i64>,
}

#[derive(Debug, Clone, Default, Serialize)]
pub struct CreateNodePoolRequest {
    pub name: String,
    pub vcpus: i64,
    pub memory_gb: i64,
    pub disk_gb: i64,
    #[serde(flatten)]
    pub sizing: PoolSizing,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub node_labels: Option<std::collections::BTreeMap<String, String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub node_taints: Option<Vec<NodeTaint>>,
}

#[derive(Debug, Clone, Serialize)]
pub struct UpsertClusterNetworkRequest {
    pub authorized_cidrs: Vec<String>,
    /// Sent as it was read, so a write of the CIDR list leaves the rate limit
    /// as it is; left out when there is none.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub api_server_rate_limit: Option<ApiServerRateLimit>,
}
