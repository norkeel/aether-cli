//! An in-memory Norkeel API with just enough behaviour for the commands: one
//! organization, its clusters, pools and network settings. It is the Go
//! CLI's fake, carried over, so the same cases test both.

use std::collections::HashMap;
use std::io::Write;
use std::sync::{Arc, Mutex, MutexGuard};
use std::time::Duration;

use axum::body::Bytes;
use axum::extract::State as AxState;
use axum::http::{HeaderMap, Method, Uri};
use axum::response::{IntoResponse, Response};
use serde_json::{Value, json};
use tokio_util::sync::CancellationToken;
use uuid::Uuid;

/// The form the API mints tokens in (norkeel_ and 64 hex characters), so
/// auth status shows its display prefix as it would for a real token.
pub const TEST_TOKEN: &str = "norkeel_0123456789abcdef0123456789abcdef0123456789abcdef0123456789";

/// How auth status shows TEST_TOKEN.
pub const MASKED_TEST_TOKEN: &str = "norkeel_01234567…";

/// The bounds on the cursors one fake hands out, far above what any test lists.
const MAX_FAKE_PAGES: usize = 1000;

pub type Hook = Box<dyn FnMut(&mut Value) + Send>;
pub type MachinesHook = Box<dyn FnMut(&mut State, &Value, Vec<Value>) -> Vec<Value> + Send>;

#[derive(Default)]
pub struct State {
    pub org: Value,
    pub org_id: Uuid,
    /// What GET /organizations lists; it starts as just org. Only org's own
    /// routes are served.
    pub orgs: Vec<Value>,
    pub versions: Vec<Value>,
    pub clusters: HashMap<Uuid, Value>,
    pub pools: HashMap<Uuid, Vec<Value>>,
    pub networks: HashMap<Uuid, Value>,
    /// The last kubeconfig rotation of a cluster that had one.
    pub rotations: HashMap<Uuid, Value>,
    /// GETs of a deleting cluster or pool before it 404s.
    pub gets_until_gone: HashMap<Uuid, i32>,
    /// Each write request body by "METHOD path".
    pub bodies: HashMap<String, Vec<u8>>,
    /// Every request served.
    pub requests: usize,
    /// Each GET's raw query by path.
    pub queries: HashMap<String, String>,
    /// > 0 splits list responses into pages of that size.
    pub page_limit: usize,
    pub cursors: HashMap<String, usize>,
    /// Makes list responses carry a next_cursor that is not a UUID.
    pub bad_cursor: bool,
    /// When set, may change the object a GET returns. The built-in
    /// transitions are picked from the status before the hook and still
    /// apply after the response, so a hook that must hold a value sets it on
    /// every call.
    pub on_cluster_get: Option<Hook>,
    pub on_pool_get: Option<Hook>,
    pub on_rotation_get: Option<Hook>,
    /// When set, replaces a pool's machine list. By default a pool has
    /// current_nodes machines, Ready on the version the control plane
    /// reports.
    pub on_machines: Option<MachinesHook>,
    /// "METHOD path-pattern" (path.Match syntax) to a status the next
    /// matching request is answered with, once. A pattern still here when
    /// the test ends fails it.
    pub fail: HashMap<String, u16>,
    /// Overrides the kubeconfig responses' body.
    pub kubeconfig_body: Option<Vec<u8>>,
    /// Requests after the first `.0` wait `.1` before they are answered.
    pub slow_after: Option<(usize, Duration)>,
    /// Problems the fake saw, reported when it is dropped.
    pub errors: Vec<String>,
}

pub struct FakeApi {
    pub url: String,
    st: Arc<Mutex<State>>,
    stop: CancellationToken,
}

impl Drop for FakeApi {
    fn drop(&mut self) {
        self.stop.cancel();
        if std::thread::panicking() {
            return;
        }
        let st = self.st();
        let mut problems = st.errors.clone();
        problems.extend(
            st.fail
                .keys()
                .map(|k| format!("injected failure {k:?} was never hit")),
        );
        assert!(problems.is_empty(), "{}", problems.join("\n"));
    }
}

impl FakeApi {
    pub async fn start() -> FakeApi {
        let org_id = Uuid::new_v4();
        let org = json!({"id": org_id, "slug": "acme", "name": "Acme"});
        let st = State {
            orgs: vec![org.clone()],
            org,
            org_id,
            versions: vec![json!({"version": "1.33", "patch": "1.33.4", "label": "stable"})],
            ..Default::default()
        };
        let st = Arc::new(Mutex::new(st));
        let app = axum::Router::new().fallback(serve).with_state(st.clone());
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}", listener.local_addr().unwrap());
        let stop = CancellationToken::new();
        let s = stop.clone();
        tokio::spawn(async move {
            let _ = axum::serve(listener, app)
                .with_graceful_shutdown(async move { s.cancelled().await })
                .await;
        });
        FakeApi { url, st, stop }
    }

    /// The state, locked: for setup between commands and reads after them.
    pub fn st(&self) -> MutexGuard<'_, State> {
        self.st.lock().unwrap_or_else(|e| e.into_inner())
    }

    pub fn org_id(&self) -> Uuid {
        self.st().org_id
    }

    pub fn add_org(&self, slug: &str) -> Value {
        let o = json!({"id": Uuid::new_v4(), "slug": slug, "name": slug.to_uppercase()});
        self.st().orgs.push(o.clone());
        o
    }

    pub fn add_cluster(&self, name: &str, public: bool) -> Uuid {
        let id = Uuid::new_v4();
        let mut st = self.st();
        let c = json!({"id": id, "org_id": st.org_id, "name": name, "region": "hel1", "k8s_version": "1.33",
            "status": "running", "public_endpoint": public, "created_at": "1970-01-01T00:00:00Z"});
        st.clusters.insert(id, c);
        st.networks.insert(id, default_network(id));
        id
    }

    pub fn add_pool(&self, cluster: Uuid, name: &str, min: i64, desired: i64, max: i64) -> Uuid {
        let id = Uuid::new_v4();
        let mut p = json!({"id": id, "cluster_id": cluster, "name": name, "vcpus": 2, "memory_gb": 4, "disk_gb": 40,
            "min_nodes": min, "desired_nodes": desired, "max_nodes": max, "current_nodes": desired, "status": "running"});
        // A range autoscales only through the budget, as the API stores it.
        if min < max {
            let b = norkeel::cli::budget_for(2, 4, min, max);
            p["min_vcpus"] = json!(b.min_vcpus);
            p["max_vcpus"] = json!(b.max_vcpus);
            p["min_memory_gb"] = json!(b.min_memory_gb);
            p["max_memory_gb"] = json!(b.max_memory_gb);
        }
        self.st().pools.entry(cluster).or_default().push(p);
        id
    }

    /// A copy of a cluster's current state.
    pub fn cluster(&self, id: Uuid) -> Option<Value> {
        self.st().clusters.get(&id).cloned()
    }

    /// Changes a stored cluster.
    pub fn edit_cluster(&self, id: Uuid, f: impl FnOnce(&mut Value)) {
        f(self.st().clusters.get_mut(&id).expect("no such cluster"));
    }

    /// A copy of a pool's current state.
    pub fn pool(&self, cluster: Uuid, name: &str) -> Option<Value> {
        self.st()
            .pools
            .get(&cluster)?
            .iter()
            .find(|p| p["name"] == name)
            .cloned()
    }

    /// Changes a stored pool.
    pub fn edit_pool(&self, cluster: Uuid, name: &str, f: impl FnOnce(&mut Value)) {
        let mut st = self.st();
        let p = st
            .pools
            .get_mut(&cluster)
            .and_then(|ps| ps.iter_mut().find(|p| p["name"] == name))
            .expect("no such pool");
        f(p);
    }

    /// A copy of a cluster's network settings.
    pub fn network(&self, id: Uuid) -> Value {
        self.st().networks[&id].clone()
    }

    /// The authorized networks of a cluster, as stored.
    pub fn cidrs(&self, id: Uuid) -> Vec<String> {
        serde_json::from_value(self.network(id)["authorized_cidrs"].clone()).unwrap()
    }

    /// Stores a cluster's authorized networks as given.
    pub fn set_cidrs(&self, id: Uuid, cidrs: &[&str]) {
        self.st().networks.get_mut(&id).unwrap()["authorized_cidrs"] = json!(cidrs);
    }

    /// The last body written to "METHOD path", path relative to the
    /// organization; None when nothing was.
    pub fn body(&self, method: &str, path: &str) -> Option<Value> {
        let st = self.st();
        let b = st.bodies.get(&format!(
            "{method} /api/v1/organizations/{}{path}",
            st.org_id
        ))?;
        Some(serde_json::from_slice(b).unwrap())
    }

    pub fn request_count(&self) -> usize {
        self.st().requests
    }

    /// The raw query of the last GET of path, path relative to the
    /// organization, if it was read at all.
    pub fn query(&self, path: &str) -> Option<String> {
        let st = self.st();
        st.queries
            .get(&format!("/api/v1/organizations/{}{path}", st.org_id))
            .cloned()
    }

    /// Answers the next "METHOD pattern" request with `status`, once.
    pub fn fail(&self, key: &str, status: u16) {
        self.st().fail.insert(key.to_string(), status);
    }
}

/// A new cluster's network settings: any address, and the default rate limit.
fn default_network(id: Uuid) -> Value {
    json!({"cluster_id": id, "authorized_cidrs": [], "api_server_rate_limit": {"burst": 20, "max_connections_per_second": 10}})
}

struct Answer {
    status: u16,
    headers: Vec<(&'static str, String)>,
    body: Vec<u8>,
}

impl IntoResponse for Answer {
    fn into_response(self) -> Response {
        let mut r = Response::builder().status(self.status);
        for (k, v) in self.headers {
            r = r.header(k, v);
        }
        r.body(axum::body::Body::from(self.body)).unwrap()
    }
}

fn write_json(status: u16, v: &Value) -> Answer {
    let mut body = serde_json::to_vec(v).unwrap();
    body.push(b'\n');
    Answer {
        status,
        headers: vec![("content-type", "application/json".into())],
        body,
    }
}

fn api_error(status: u16, code: &str, msg: &str, details: Vec<Value>) -> Answer {
    let mut e = json!({"code": code, "message": msg});
    if !details.is_empty() {
        e["details"] = Value::Array(details);
    }
    let mut a = write_json(status, &json!({"error": e}));
    a.headers.push(("x-request-id", "req-123".into()));
    a
}

/// Go's path.Match for the patterns the tests use: `*` is any run of
/// characters other than `/`.
fn path_match(pattern: &str, path: &str) -> bool {
    match pattern.split_once('*') {
        None => pattern == path,
        Some((pre, rest)) => {
            let Some(tail) = path.strip_prefix(pre) else {
                return false;
            };
            (0..=tail.len())
                .take_while(|&i| !tail[..i].contains('/'))
                .any(|i| tail.is_char_boundary(i) && path_match(rest, &tail[i..]))
        }
    }
}

fn query_param(q: &str, key: &str) -> String {
    url::form_urlencoded::parse(q.as_bytes())
        .find(|(k, _)| k == key)
        .map(|(_, v)| v.into_owned())
        .unwrap_or_default()
}

/// The page of items the request's cursor points at, and the next cursor,
/// following page_limit.
fn paged(st: &mut State, query: &str, items: Vec<Value>) -> (Vec<Value>, Value) {
    if st.bad_cursor {
        return (items, json!("not-a-uuid"));
    }
    if st.page_limit == 0 {
        return (items, Value::Null);
    }
    // A list that shrank since the cursor was handed out ends at its new end.
    let off = st
        .cursors
        .get(&query_param(query, "cursor"))
        .copied()
        .unwrap_or(0)
        .min(items.len());
    let end = (off + st.page_limit).min(items.len());
    if end == items.len() {
        return (items[off..].to_vec(), Value::Null);
    }
    // A client that does not send next_cursor back gets the first page
    // again, with a new cursor, forever: fail the test instead of hanging.
    if st.cursors.len() >= MAX_FAKE_PAGES {
        st.errors.push(format!(
            "served {} pages: the client does not follow next_cursor",
            st.cursors.len()
        ));
        return (items[off..].to_vec(), Value::Null);
    }
    let next = Uuid::new_v4().to_string();
    st.cursors.insert(next.clone(), end);
    (items[off..end].to_vec(), json!(next))
}

fn list(st: &mut State, query: &str, items: Vec<Value>) -> Answer {
    let (items, next) = paged(st, query, items);
    let mut v = json!({"items": items});
    if !next.is_null() {
        v["next_cursor"] = next;
    }
    write_json(200, &v)
}

async fn serve(
    AxState(st): AxState<Arc<Mutex<State>>>,
    method: Method,
    uri: Uri,
    headers: HeaderMap,
    body: Bytes,
) -> Answer {
    let delay = {
        let st = st.lock().unwrap_or_else(|e| e.into_inner());
        st.slow_after
            .filter(|(n, _)| st.requests >= *n)
            .map(|(_, d)| d)
    };
    if let Some(d) = delay {
        tokio::time::sleep(d).await;
    }
    let mut st = st.lock().unwrap_or_else(|e| e.into_inner());
    let auth = headers
        .get("authorization")
        .and_then(|v| v.to_str().ok())
        .unwrap_or_default()
        .to_string();
    handle(
        &mut st,
        method.as_str(),
        uri.path(),
        uri.query().unwrap_or_default(),
        &auth,
        &body,
    )
}

fn handle(
    st: &mut State,
    method: &str,
    path: &str,
    query: &str,
    auth: &str,
    body: &[u8],
) -> Answer {
    st.requests += 1;
    if method == "GET" {
        st.queries.insert(path.to_string(), query.to_string());
    }
    let hit = st.fail.keys().find(|k| {
        let (m, pattern) = k.split_once(' ').unwrap();
        m == method && path_match(pattern, path)
    });
    if let Some(k) = hit.cloned() {
        let status = st.fail.remove(&k).unwrap();
        return api_error(status, "injected", "injected failure", vec![]);
    }
    if path == "/api/v1/k8s-versions" {
        return write_json(200, &json!({"items": st.versions}));
    }
    // Regions are public: served without a token, but a wrong one is refused.
    if auth != format!("Bearer {TEST_TOKEN}") && (path != "/api/v1/regions" || !auth.is_empty()) {
        return api_error(401, "unauthorized", "invalid token", vec![]);
    }
    if method != "GET" {
        st.bodies.insert(format!("{method} {path}"), body.to_vec());
    }
    let parts: Vec<&str> = path.trim_start_matches("/api/v1/").split('/').collect();
    if parts == ["regions"] {
        return write_json(
            200,
            &json!({"items": [
                {"id": "hel1", "name": "Helsinki", "location": "FI", "available": true},
                {"id": "fsn1", "name": "Falkenstein", "location": "DE", "available": false},
            ]}),
        );
    }
    if parts == ["organizations"] {
        let orgs = st.orgs.clone();
        return list(st, query, orgs);
    }
    if parts.len() < 2 || parts[0] != "organizations" || parts[1] != st.org_id.to_string() {
        return api_error(404, "not_found", "no such organization", vec![]);
    }
    let parts = &parts[2..];
    match parts {
        [] => write_json(200, &st.org),
        ["clusters"] if method == "GET" => {
            let want = query_param(query, "status");
            let mut items: Vec<Value> = st
                .clusters
                .values()
                .filter(|c| want.is_empty() || c["status"] == want.as_str())
                .cloned()
                .collect();
            items.sort_by(|a, b| a["name"].as_str().cmp(&b["name"].as_str()));
            list(st, query, items)
        }
        ["clusters"] if method == "POST" => {
            let req: Value = serde_json::from_slice(body).unwrap_or_default();
            let id = Uuid::new_v4();
            let mut c = json!({"id": id, "org_id": st.org_id, "name": req["name"], "region": req["region"],
                "k8s_version": req["k8s_version"], "status": "provisioning", "created_at": "0001-01-01T00:00:00Z"});
            if !req["public_endpoint"].is_null() {
                c["public_endpoint"] = req["public_endpoint"].clone();
            }
            if !req["plan"].is_null() {
                c["plan_slug"] = req["plan"].clone();
            }
            st.clusters.insert(id, c.clone());
            st.networks.insert(id, default_network(id));
            write_json(202, &c)
        }
        ["clusters", id, rest @ ..] => {
            let Some(id) = Uuid::parse_str(id)
                .ok()
                .filter(|id| st.clusters.contains_key(id))
            else {
                return api_error(404, "not_found", "cluster not found", vec![]);
            };
            serve_cluster(st, method, path, query, id, rest, body)
        }
        _ => api_error(404, "not_found", &format!("no route {path}"), vec![]),
    }
}

/// Net.ParseCIDR, as the API validates each authorized network.
fn go_parse_cidr_ok(s: &str) -> bool {
    !norkeel::netlist::api_rejects(s)
}

fn serve_cluster(
    st: &mut State,
    method: &str,
    path: &str,
    query: &str,
    id: Uuid,
    rest: &[&str],
    body: &[u8],
) -> Answer {
    match rest {
        [] if method == "GET" => {
            let status = st.clusters[&id]["status"]
                .as_str()
                .unwrap_or_default()
                .to_string();
            if status == "deleting" {
                let left = st.gets_until_gone.entry(id).or_insert(0);
                if *left == 0 {
                    st.clusters.remove(&id);
                    return api_error(404, "not_found", "cluster not found", vec![]);
                }
                *left -= 1;
            }
            let mut hook = st.on_cluster_get.take();
            let c = st.clusters.get_mut(&id).unwrap();
            if let Some(h) = hook.as_mut() {
                h(c);
            }
            let answer = write_json(200, c);
            match status.as_str() {
                // The next read finds it running.
                "provisioning" => c["status"] = json!("running"),
                // The next read finds it running the target version.
                "upgrading" => {
                    c["status"] = json!("running");
                    c["observed_kubernetes_version"] = json!(format!(
                        "v{}.1",
                        c["k8s_version"].as_str().unwrap_or_default()
                    ));
                }
                _ => {}
            }
            st.on_cluster_get = hook;
            answer
        }
        ["upgrade"] if method == "POST" => {
            let req: Value = serde_json::from_slice(body).unwrap_or_default();
            let c = st.clusters.get_mut(&id).unwrap();
            c["status"] = json!("upgrading");
            c["k8s_version"] = req["target_version"].clone();
            write_json(
                202,
                &json!({"cluster": c, "workers_error": "pool burst is suspended"}),
            )
        }
        [] if method == "DELETE" => {
            st.clusters.get_mut(&id).unwrap()["status"] = json!("deleting");
            st.gets_until_gone.insert(id, 1);
            write_json(202, &json!({"status": "deleting"}))
        }
        ["network"] if method == "GET" => write_json(200, &st.networks[&id]),
        ["network"] if method == "PUT" => {
            let req: Value = serde_json::from_slice(body).unwrap_or_default();
            // The API checks every entry with net.ParseCIDR and refuses the
            // whole write on one that fails, so a bare address or a legacy
            // entry is refused.
            let cidrs: Vec<String> =
                serde_json::from_value(req["authorized_cidrs"].clone()).unwrap_or_default();
            let invalid: Vec<Value> = cidrs
                .iter()
                .enumerate()
                .filter(|(_, c)| !go_parse_cidr_ok(c))
                .map(|(i, c)| json!({"field": "authorized_cidrs", "code": "invalid_cidr", "message": format!("Invalid CIDR at index {i}: {c}")}))
                .collect();
            if !invalid.is_empty() {
                return api_error(
                    422,
                    "validation_error",
                    "Request validation failed",
                    invalid,
                );
            }
            let n = st.networks.get_mut(&id).unwrap();
            n["authorized_cidrs"] = req["authorized_cidrs"].clone();
            n["api_server_rate_limit"] = req["api_server_rate_limit"].clone();
            write_json(200, n)
        }
        [kind @ ("kubeconfig" | "proxy-kubeconfig")] => {
            let proxy = *kind == "proxy-kubeconfig";
            let mut headers = vec![("content-type", "application/yaml".to_string())];
            let mut kc = if proxy {
                b"kind: Config\n# proxy\n".to_vec()
            } else {
                b"kind: Config\n# admin\n".to_vec()
            };
            if proxy {
                headers.push(("x-norkeel-token-id", "tok-1".into()));
            }
            if let Some(b) = &st.kubeconfig_body {
                kc = b.clone();
            }
            Answer {
                status: 200,
                headers,
                body: kc,
            }
        }
        ["kubeconfig", "rotation"] if method == "POST" => {
            let status = st.clusters[&id]["status"].as_str().unwrap_or_default();
            if status != "running" {
                let msg = format!("Cluster is not yet ready. Current status: {status}");
                return api_error(409, "not_ready", &msg, vec![]);
            }
            let r = json!({"state": "rotating", "requested_at": "2027-01-01T04:00:00.25Z", "download_ready": false});
            st.rotations.insert(id, r.clone());
            write_json(202, &r)
        }
        ["kubeconfig", "rotation"] if method == "GET" => {
            let mut hook = st.on_rotation_get.take();
            let r = st.rotations.entry(id).or_insert_with(
                || json!({"state": "none", "requested_at": null, "download_ready": true}),
            );
            let rotating = r["state"] == "rotating";
            if let Some(h) = hook.as_mut() {
                h(r);
            }
            let answer = write_json(200, r);
            if rotating {
                // The next read finds it done.
                r["state"] = json!("done");
                r["download_ready"] = json!(true);
            }
            st.on_rotation_get = hook;
            answer
        }
        ["nodepools"] if method == "GET" => {
            let items = st.pools.get(&id).cloned().unwrap_or_default();
            list(st, query, items)
        }
        ["nodepools"] if method == "POST" => {
            let req: Value = serde_json::from_slice(body).unwrap_or_default();
            let desired = req["desired_nodes"].as_i64().unwrap_or(1);
            // The range defaults to the count: a fixed pool.
            let lo = req["min_nodes"].as_i64().unwrap_or(desired);
            let hi = req["max_nodes"].as_i64().unwrap_or(desired);
            if lo > desired || desired > hi {
                return api_error(
                    422,
                    "validation_error",
                    "min_nodes <= desired_nodes <= max_nodes",
                    vec![],
                );
            }
            let mut p = json!({"id": Uuid::new_v4(), "cluster_id": id, "name": req["name"], "vcpus": req["vcpus"],
                "memory_gb": req["memory_gb"], "disk_gb": req["disk_gb"], "desired_nodes": desired, "min_nodes": lo,
                "max_nodes": hi, "current_nodes": 0, "status": "provisioning"});
            for k in [
                "min_vcpus",
                "max_vcpus",
                "min_memory_gb",
                "max_memory_gb",
                "node_labels",
                "node_taints",
            ] {
                if !req[k].is_null() {
                    p[k] = req[k].clone();
                }
            }
            if let Some(msg) = fake_budget_err(&p) {
                return api_error(422, "validation_error", msg, vec![]);
            }
            st.pools.entry(id).or_default().push(p.clone());
            write_json(202, &p)
        }
        ["nodepools", pid, tail @ ..] => {
            let Some(i) = st
                .pools
                .get(&id)
                .and_then(|ps| ps.iter().position(|p| p["id"] == *pid))
            else {
                return api_error(404, "not_found", "pool not found", vec![]);
            };
            match tail {
                ["machines"] if method == "GET" => serve_machines(st, id, i),
                [] => serve_pool(st, method, path, id, i, body),
                _ => api_error(404, "not_found", &format!("no route {path}"), vec![]),
            }
        }
        _ => api_error(404, "not_found", &format!("no route {path}"), vec![]),
    }
}

/// A pool's machines: current_nodes of them, Ready on the version the
/// control plane reports, unless on_machines says otherwise.
fn serve_machines(st: &mut State, cluster: Uuid, i: usize) -> Answer {
    let version = st.clusters[&cluster]["observed_kubernetes_version"]
        .as_str()
        .unwrap_or_default()
        .to_string();
    let p = st.pools[&cluster][i].clone();
    let n = p["current_nodes"].as_i64().unwrap_or(0);
    let mut ms: Vec<Value> = (0..n)
        .map(|k| json!({"name": format!("{}-{k}", p["name"].as_str().unwrap_or_default()), "status": "Ready", "k8s_version": version}))
        .collect();
    let mut hook = st.on_machines.take();
    if let Some(h) = hook.as_mut() {
        ms = h(st, &p, ms);
    }
    st.on_machines = hook;
    write_json(200, &json!({"items": ms}))
}

fn int(v: &Value, k: &str) -> i64 {
    v[k].as_i64().unwrap_or(0)
}

fn serve_pool(
    st: &mut State,
    method: &str,
    path: &str,
    cluster: Uuid,
    i: usize,
    body: &[u8],
) -> Answer {
    match method {
        "GET" => {
            let status = st.pools[&cluster][i]["status"]
                .as_str()
                .unwrap_or_default()
                .to_string();
            let pid = Uuid::parse_str(st.pools[&cluster][i]["id"].as_str().unwrap()).unwrap();
            if status == "deleting" {
                let left = st.gets_until_gone.entry(pid).or_insert(0);
                if *left > 0 {
                    *left -= 1;
                } else {
                    st.pools.get_mut(&cluster).unwrap().remove(i);
                    return api_error(404, "not_found", "pool not found", vec![]);
                }
            }
            let mut hook = st.on_pool_get.take();
            let p = &mut st.pools.get_mut(&cluster).unwrap()[i];
            if let Some(h) = hook.as_mut() {
                h(p);
            }
            let answer = write_json(200, p);
            if status == "provisioning" || status == "scaling" {
                // Each read brings one node up (or down, when scaling in)
                // until the pool has its desired count.
                let (cur, des) = (int(p, "current_nodes"), int(p, "desired_nodes"));
                let cur = cur + (des - cur).signum();
                p["current_nodes"] = json!(cur);
                if cur == des {
                    p["status"] = json!("running");
                }
            }
            st.on_pool_get = hook;
            answer
        }
        "DELETE" => {
            let p = &mut st.pools.get_mut(&cluster).unwrap()[i];
            p["status"] = json!("deleting");
            let pid = Uuid::parse_str(p["id"].as_str().unwrap()).unwrap();
            st.gets_until_gone.insert(pid, 1);
            write_json(202, &json!({"status": "deleting"}))
        }
        "PUT" => {
            let p = &mut st.pools.get_mut(&cluster).unwrap()[i];
            if !p["suspended_at"].is_null() {
                return api_error(
                    409,
                    "pool_suspended",
                    "the pool is suspended for an unpaid invoice",
                    vec![],
                );
            }
            let req: Value = serde_json::from_slice(body).unwrap_or_default();
            // Every field merges over the stored one, as the API's COALESCE does.
            let mut next = p.clone();
            for k in [
                "desired_nodes",
                "min_nodes",
                "max_nodes",
                "min_vcpus",
                "max_vcpus",
                "min_memory_gb",
                "max_memory_gb",
            ] {
                if !req[k].is_null() {
                    next[k] = req[k].clone();
                }
            }
            if int(&next, "min_nodes") > int(&next, "desired_nodes")
                || int(&next, "desired_nodes") > int(&next, "max_nodes")
            {
                return api_error(
                    422,
                    "validation_error",
                    "min_nodes <= desired_nodes <= max_nodes",
                    vec![],
                );
            }
            if let Some(msg) = fake_budget_err(&next) {
                return api_error(422, "validation_error", msg, vec![]);
            }
            if int(&next, "current_nodes") != int(&next, "desired_nodes") {
                next["status"] = json!("scaling");
            }
            *p = next;
            write_json(200, p)
        }
        _ => api_error(
            404,
            "not_found",
            &format!("no route {method} {path}"),
            vec![],
        ),
    }
}

/// The API's budget check (model validateBudget): no budget is a fixed pool;
/// a set one fits a node at its maximum, covers one at a non-zero minimum
/// and is not inverted.
fn fake_budget_err(p: &Value) -> Option<&'static str> {
    let (min_v, max_v, min_m, max_m) = (
        int(p, "min_vcpus"),
        int(p, "max_vcpus"),
        int(p, "min_memory_gb"),
        int(p, "max_memory_gb"),
    );
    let (v, m) = (int(p, "vcpus"), int(p, "memory_gb"));
    if min_v == 0 && max_v == 0 && min_m == 0 && max_m == 0 {
        None
    } else if max_v < v || max_m < m {
        Some("max_vcpus/max_memory_gb must fit at least one node")
    } else if (min_v != 0 && min_v < v) || (min_m != 0 && min_m < m) {
        Some("min_vcpus/min_memory_gb must cover at least one node")
    } else if min_v > max_v || min_m > max_m {
        Some("budget minimum above maximum")
    } else {
        None
    }
}

/// A writer tests can read back.
#[derive(Clone, Default)]
pub struct Buf(Arc<Mutex<Vec<u8>>>);

impl Buf {
    pub fn text(&self) -> String {
        String::from_utf8_lossy(&self.0.lock().unwrap()).into_owned()
    }
}

impl Write for Buf {
    fn write(&mut self, b: &[u8]) -> std::io::Result<usize> {
        self.0.lock().unwrap().extend_from_slice(b);
        Ok(b.len())
    }
    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

pub type SecretFn = Arc<dyn Fn() -> norkeel::error::Result<String> + Send + Sync>;

/// Runs the CLI against the fake API with a temporary settings file.
pub struct Harness {
    pub api: FakeApi,
    pub env: HashMap<String, String>,
    pub stdin: String,
    /// Makes standard input wait (for two seconds, then end) instead of
    /// reading `stdin`: a prompt nobody answers.
    pub stdin_blocks: bool,
    pub terminal: bool,
    /// The no-echo terminal prompt; None makes it wait until cancelled.
    pub secret: Option<SecretFn>,
    /// Cancelled from outside to stand in for Ctrl-C.
    pub cancel: CancellationToken,
    pub dir: tempfile::TempDir,
}

/// The result of one run: stdout, stderr and the exit code.
#[derive(Debug)]
pub struct Run {
    pub out: String,
    pub err: String,
    pub code: i32,
}

impl Run {
    /// Panics with the run's output unless it exited 0.
    #[track_caller]
    pub fn ok(self) -> Run {
        assert_eq!(
            self.code, 0,
            "exit {}: stdout {:?}, stderr {:?}",
            self.code, self.out, self.err
        );
        self
    }

    /// Panics unless it failed with `want` in stderr.
    #[track_caller]
    pub fn fails_with(self, want: &str) -> Run {
        assert!(
            self.code != 0 && self.err.contains(want),
            "want a failure with {want:?}; exit {}, stderr {:?}",
            self.code,
            self.err
        );
        self
    }
}

impl Harness {
    pub async fn new() -> Harness {
        let api = FakeApi::start().await;
        let dir = tempfile::tempdir().unwrap();
        let env = HashMap::from([
            (
                "NORKEEL_CONFIG".to_string(),
                dir.path()
                    .join("norkeel")
                    .join("config.json")
                    .display()
                    .to_string(),
            ),
            ("NORKEEL_ENDPOINT".to_string(), api.url.clone()),
        ]);
        Harness {
            api,
            env,
            stdin: String::new(),
            stdin_blocks: false,
            terminal: false,
            secret: Some(Arc::new(|| Ok(TEST_TOKEN.to_string()))),
            cancel: CancellationToken::new(),
            dir,
        }
    }

    /// Sets the token through the environment.
    pub fn signed_in(mut self) -> Harness {
        self.env
            .insert("NORKEEL_API_TOKEN".into(), TEST_TOKEN.into());
        self
    }

    pub fn config_path(&self) -> std::path::PathBuf {
        self.env["NORKEEL_CONFIG"].clone().into()
    }

    /// The settings file as the CLI left it.
    pub fn saved(&self) -> norkeel::config::File {
        norkeel::config::load(&self.config_path()).unwrap()
    }

    pub async fn run(&self, args: &[&str]) -> Run {
        let mut args: Vec<String> = args.iter().map(|s| s.to_string()).collect();
        // A --wait that a regression keeps from finishing must fail the test
        // quickly, not poll every millisecond until the 30-minute default.
        // The default itself is checked by its own test. A flag counts in
        // both its "--flag value" and "--flag=value" forms.
        let has = |name: &str| {
            args.iter()
                .any(|a| a == name || a.starts_with(&format!("{name}=")))
        };
        if has("--wait") && !has("--timeout") {
            args.extend(["--timeout".into(), "10s".into()]);
        }
        args.insert(0, "norkeel".into());
        let (out, err) = (Buf::default(), Buf::default());
        let env = self.env.clone();
        let terminal = self.terminal;
        let secret = self.secret.clone();
        let io = norkeel::Io {
            stdin: Arc::new(Mutex::new(if self.stdin_blocks {
                Box::new(std::io::BufReader::new(Silent))
            } else {
                Box::new(std::io::Cursor::new(self.stdin.clone().into_bytes()))
            })),
            out: Box::new(out.clone()),
            err: Box::new(err.clone()),
            getenv: Box::new(move |k| env.get(k).cloned().unwrap_or_default()),
            is_terminal: Box::new(move || terminal),
            read_secret: Box::new(move |cancel| {
                let secret = secret.clone();
                Box::pin(async move {
                    match secret {
                        Some(f) => f(),
                        None => {
                            cancel.cancelled().await;
                            Err(norkeel::error::Error::Interrupted)
                        }
                    }
                })
            }),
            poll_interval: Duration::from_millis(1),
            cancel: self.cancel.clone(),
        };
        let code = norkeel::run(args, io).await;
        Run {
            out: out.text(),
            err: err.text(),
            code,
        }
    }
}

/// Collapses the padding of aligned columns, so tests can match
/// "Label: value" and table rows without depending on column widths.
pub fn squash(s: &str) -> String {
    s.split('\n')
        .map(|l| l.split_whitespace().collect::<Vec<_>>().join(" "))
        .collect::<Vec<_>>()
        .join("\n")
}

/// A table's rows without the header and the ID column, padding collapsed.
pub fn table_rows(out: &str) -> Vec<String> {
    out.trim()
        .lines()
        .skip(1)
        .map(|l| l.split_whitespace().skip(1).collect::<Vec<_>>().join(" "))
        .collect()
}

/// Fails unless path is readable by its owner only. Windows has no Unix
/// permission bits to check.
#[track_caller]
pub fn require_private(path: &std::path::Path) {
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = std::fs::metadata(path).unwrap().permissions().mode() & 0o777;
        assert_eq!(
            mode,
            0o600,
            "{} has mode {mode:04o}, want 0600",
            path.display()
        );
    }
    #[cfg(not(unix))]
    let _ = path;
}

/// The required size flags of nodepools create.
pub const POOL_SIZE_FLAGS: [&str; 6] = ["--vcpus", "2", "--memory", "4", "--disk", "40"];

/// Standard input nobody types into: a read waits two seconds, then the
/// input ends.
struct Silent;

impl std::io::Read for Silent {
    fn read(&mut self, _: &mut [u8]) -> std::io::Result<usize> {
        std::thread::sleep(Duration::from_secs(2));
        Ok(0)
    }
}
