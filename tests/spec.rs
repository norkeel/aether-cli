//! The models' field names match the vendored OpenAPI spec (api/openapi.yaml),
//! so a renamed or misspelt field fails here rather than reading as empty.
//! It does the job the Go CLI's "generated client is up to date" check did.

use std::collections::BTreeSet;

use norkeel::models::*;
use serde::de::{self, Deserialize, Visitor};
use serde_json::Value;

/// A Deserializer that only records the field names a struct asks for.
struct Fields(Vec<&'static str>);

#[derive(Debug)]
struct Stop;

impl std::fmt::Display for Stop {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("stop")
    }
}

impl std::error::Error for Stop {}

impl de::Error for Stop {
    fn custom<T: std::fmt::Display>(_: T) -> Self {
        Stop
    }
}

impl<'de> de::Deserializer<'de> for &mut Fields {
    type Error = Stop;

    fn deserialize_struct<V: Visitor<'de>>(
        self,
        _: &'static str,
        fields: &'static [&'static str],
        _: V,
    ) -> Result<V::Value, Stop> {
        self.0.extend_from_slice(fields);
        Err(Stop)
    }

    fn deserialize_any<V: Visitor<'de>>(self, _: V) -> Result<V::Value, Stop> {
        Err(Stop)
    }

    serde::forward_to_deserialize_any! {
        bool i8 i16 i32 i64 i128 u8 u16 u32 u64 u128 f32 f64 char str string bytes byte_buf option unit
        unit_struct newtype_struct seq tuple tuple_struct map enum identifier ignored_any
    }
}

fn read_fields<'de, T: Deserialize<'de>>() -> BTreeSet<String> {
    let mut f = Fields(Vec::new());
    let _ = T::deserialize(&mut f);
    assert!(
        !f.0.is_empty(),
        "{} named no fields",
        std::any::type_name::<T>()
    );
    f.0.into_iter().map(String::from).collect()
}

fn sent_fields<T: serde::Serialize>(v: &T) -> BTreeSet<String> {
    match serde_json::to_value(v).unwrap() {
        Value::Object(m) => m.keys().cloned().collect(),
        other => panic!("not an object: {other}"),
    }
}

fn spec() -> Value {
    let text =
        std::fs::read_to_string(concat!(env!("CARGO_MANIFEST_DIR"), "/api/openapi.yaml")).unwrap();
    serde_norway::from_str(&text).unwrap()
}

fn properties(schema: &Value) -> BTreeSet<String> {
    schema["properties"]
        .as_object()
        .unwrap_or_else(|| panic!("no properties: {schema}"))
        .keys()
        .cloned()
        .collect()
}

fn check(what: &str, ours: BTreeSet<String>, theirs: BTreeSet<String>) {
    let unknown: Vec<_> = ours.difference(&theirs).collect();
    assert!(
        unknown.is_empty(),
        "{what}: fields the spec does not have: {unknown:?}"
    );
}

#[test]
fn response_models_match_the_spec() {
    let spec = spec();
    let schema = |name: &str| properties(&spec["components"]["schemas"][name]);
    check(
        "Organization",
        read_fields::<Organization>(),
        schema("Organization"),
    );
    check(
        "K8sVersionInfo",
        read_fields::<K8sVersionInfo>(),
        schema("K8sVersionInfo"),
    );
    check("Cluster", read_fields::<Cluster>(), schema("Cluster"));
    check("NodeTaint", read_fields::<NodeTaint>(), schema("NodeTaint"));
    check("NodePool", read_fields::<NodePool>(), schema("NodePool"));
    check("Machine", read_fields::<Machine>(), schema("Machine"));
    check(
        "APIServerRateLimit",
        read_fields::<ApiServerRateLimit>(),
        schema("APIServerRateLimit"),
    );
    check(
        "ClusterNetwork",
        read_fields::<ClusterNetwork>(),
        schema("ClusterNetwork"),
    );
    check(
        "UpgradeResponse",
        read_fields::<UpgradeResponse>(),
        schema("UpgradeResponse"),
    );
    check(
        "KubeconfigRotation",
        read_fields::<KubeconfigRotation>(),
        schema("KubeconfigRotation"),
    );
    check(
        "ValidationError",
        read_fields::<ValidationError>(),
        schema("ValidationError"),
    );
    let error = &spec["components"]["schemas"]["ErrorResponse"];
    check(
        "ErrorResponse",
        read_fields::<ErrorResponse>(),
        properties(error),
    );
    check(
        "ErrorResponse.error",
        read_fields::<ErrorBody>(),
        properties(&error["properties"]["error"]),
    );
    let regions = &spec["paths"]["/api/v1/regions"]["get"]["responses"]["200"]["content"]["application/json"]
        ["schema"];
    check(
        "Region",
        read_fields::<Region>(),
        properties(&regions["properties"]["items"]["items"]),
    );
}

#[test]
fn request_bodies_match_the_spec() {
    let spec = spec();
    let schema = |name: &str| properties(&spec["components"]["schemas"][name]);
    let sizing = PoolSizing {
        min_nodes: Some(1),
        max_nodes: Some(3),
        desired_nodes: Some(1),
        min_vcpus: Some(1),
        max_vcpus: Some(8),
        min_memory_gb: Some(1),
        max_memory_gb: Some(16),
    };
    check(
        "UpdateNodePoolRequest",
        sent_fields(&sizing),
        schema("UpdateNodePoolRequest"),
    );
    let create_pool = CreateNodePoolRequest {
        sizing,
        node_labels: Some(Default::default()),
        node_taints: Some(Vec::new()),
        ..Default::default()
    };
    check(
        "CreateNodePoolRequest",
        sent_fields(&create_pool),
        schema("CreateNodePoolRequest"),
    );
    let create_cluster = CreateClusterRequest {
        plan: Some("p".into()),
        public_endpoint: Some(true),
        ..Default::default()
    };
    check(
        "CreateClusterRequest",
        sent_fields(&create_cluster),
        schema("CreateClusterRequest"),
    );
    check(
        "UpgradeRequest",
        sent_fields(&UpgradeRequest::default()),
        schema("UpgradeRequest"),
    );
    let network = UpsertClusterNetworkRequest {
        authorized_cidrs: Vec::new(),
        api_server_rate_limit: Some(ApiServerRateLimit::default()),
    };
    check(
        "UpsertClusterNetworkRequest",
        sent_fields(&network),
        schema("UpsertClusterNetworkRequest"),
    );
}
