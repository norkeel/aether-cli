//! The HTTP client for the Norkeel API: it sends the token only where it is
//! safe to, speaks TLS with a post-quantum key exchange first, and turns error
//! responses into readable errors.

use std::sync::Arc;
use std::time::Duration;

use reqwest::Method;
use reqwest::header::{AUTHORIZATION, CONTENT_TYPE, HeaderMap, USER_AGENT};
use serde::Serialize;
use serde::de::DeserializeOwned;
use serde_json::Value;
use tokio_util::sync::CancellationToken;
use url::Url;

use crate::err;
use crate::error::{ApiError, Error, Result};
use crate::models::ErrorResponse;

/// How long one request may take.
const REQUEST_TIMEOUT: Duration = Duration::from_secs(60);

/// The most redirects one request follows.
const MAX_REDIRECTS: usize = 10;

/// The key exchange groups the CLI offers, most preferred first: the hybrid
/// post-quantum X25519MLKEM768, then the classical groups for servers that do
/// not speak it yet. A test keeps the hybrid first.
pub fn crypto_provider() -> rustls::crypto::CryptoProvider {
    use rustls::crypto::aws_lc_rs::kx_group;
    let mut p = rustls::crypto::aws_lc_rs::default_provider();
    p.kx_groups = vec![
        kx_group::X25519MLKEM768,
        kx_group::X25519,
        kx_group::SECP256R1,
        kx_group::SECP384R1,
    ];
    p
}

/// The TLS settings: the provider above, TLS 1.2 and 1.3, and the operating
/// system's trust store for the server's certificate.
pub fn tls_config() -> Result<rustls::ClientConfig> {
    use rustls_platform_verifier::BuilderVerifierExt;
    let mut cfg = rustls::ClientConfig::builder_with_provider(Arc::new(crypto_provider()))
        .with_safe_default_protocol_versions()
        .and_then(|b| b.with_platform_verifier())
        .map_err(|e| err!("cannot set up TLS: {e}"))?
        .with_no_client_auth();
    cfg.alpn_protocols = vec![b"h2".to_vec(), b"http/1.1".to_vec()];
    Ok(cfg)
}

/// Whether a bearer token may be sent to `u`: https, or plain http to a
/// loopback host only (a local API under test).
pub fn endpoint_is_safe(u: &Url) -> bool {
    let Some(host) = u.host() else { return false };
    match u.scheme() {
        "https" => true,
        "http" => is_loopback(&host),
        _ => false,
    }
}

fn is_loopback(h: &url::Host<&str>) -> bool {
    match h {
        url::Host::Domain(d) => *d == "localhost",
        url::Host::Ipv4(ip) => ip.is_loopback(),
        // An IPv4-mapped loopback (::ffff:127.0.0.1) is a loopback too.
        url::Host::Ipv6(ip) => {
            ip.is_loopback() || ip.to_ipv4_mapped().is_some_and(|v4| v4.is_loopback())
        }
    }
}

/// `u` with any password replaced, for messages.
fn redacted(u: &Url) -> String {
    let mut u = u.clone();
    if u.password().is_some() {
        let _ = u.set_password(Some("xxxxx"));
    }
    u.to_string()
}

/// A response: its status, headers and whole body.
pub struct Response {
    pub status: u16,
    pub headers: HeaderMap,
    pub body: Vec<u8>,
}

impl Response {
    pub fn header(&self, name: &str) -> &str {
        self.headers
            .get(name)
            .and_then(|v| v.to_str().ok())
            .unwrap_or("")
    }

    /// Ok when the status is one of `want`, and the API's error otherwise.
    pub fn check(&self, want: &[u16]) -> Result<()> {
        if want.contains(&self.status) {
            return Ok(());
        }
        let mut e = ApiError {
            status: self.status,
            request_id: self.header("x-request-id").to_string(),
            ..Default::default()
        };
        if let Ok(er) = serde_json::from_slice::<ErrorResponse>(&self.body) {
            e.code = er.error.code;
            e.message = er.error.message;
            e.fields = er.error.details.unwrap_or_default();
        }
        if e.message.is_empty()
            && e.code.is_empty()
            && !self.body.is_empty()
            && self.body.len() < 300
        {
            let text = String::from_utf8_lossy(&self.body);
            if !text.contains('<') {
                e.message = text.trim().to_string();
            }
        }
        Err(Error::Api(e))
    }

    /// The body as JSON. A body that is not JSON (an HTML page from a proxy,
    /// or a web app at the endpoint) is an error that says so.
    pub fn json(&self) -> Result<Value> {
        serde_json::from_slice(&self.body).map_err(|_| {
            err!(
                "the API answered HTTP {} without a JSON body (Content-Type {:?}); check that the endpoint is the Norkeel API",
                self.status,
                self.header("content-type")
            )
        })
    }
}

/// Reads a typed view of an API object.
pub fn decode<T: DeserializeOwned>(v: &Value) -> Result<T> {
    T::deserialize(v).map_err(|e| err!("the API answered with an object the CLI cannot read: {e}"))
}

/// A client for one endpoint, sending one token.
#[derive(Clone)]
pub struct Client {
    http: reqwest::Client,
    base: String,
    token: String,
    user_agent: String,
    cancel: CancellationToken,
}

impl Client {
    /// A client for `endpoint` that sends `token` as a bearer token. The
    /// endpoint must be safe for the token (see [`endpoint_is_safe`]); anything
    /// else is refused before a request is made. `cancel` gives up the request
    /// in flight (Ctrl-C).
    pub fn new(
        endpoint: &str,
        token: &str,
        user_agent: &str,
        cancel: CancellationToken,
    ) -> Result<Client> {
        let unsafe_endpoint = || {
            err!(
                "endpoint {endpoint:?} would send the API token in cleartext or has no host; use https (plain http is accepted for localhost only)"
            )
        };
        let u = match Url::parse(endpoint) {
            Ok(u) => u,
            Err(url::ParseError::RelativeUrlWithoutBase) => return Err(unsafe_endpoint()),
            Err(e) => return Err(err!("endpoint {endpoint:?} is not a valid URL: {e}")),
        };
        if !endpoint_is_safe(&u) {
            return Err(unsafe_endpoint());
        }
        // A redirect must meet the same bar, or an https endpoint that
        // redirects to plain http would carry the token in cleartext.
        let policy = reqwest::redirect::Policy::custom(|attempt| {
            if !endpoint_is_safe(attempt.url()) {
                let msg = format!(
                    "refusing a redirect to {}: it would send the API token in cleartext",
                    redacted(attempt.url())
                );
                return attempt.error(msg);
            }
            if attempt.previous().len() >= MAX_REDIRECTS {
                return attempt.error(format!("stopped after {MAX_REDIRECTS} redirects"));
            }
            attempt.follow()
        });
        let mut b = reqwest::Client::builder()
            .tls_backend_preconfigured(tls_config()?)
            .timeout(REQUEST_TIMEOUT)
            .redirect(policy);
        // A local API is never reached through a proxy.
        if u.host().is_some_and(|h| is_loopback(&h)) {
            b = b.no_proxy();
        }
        let http = b
            .build()
            .map_err(|e| err!("cannot set up the HTTP client: {}", chain(&e)))?;
        Ok(Client {
            http,
            base: endpoint.trim_end_matches('/').to_string(),
            token: token.to_string(),
            user_agent: user_agent.to_string(),
            cancel,
        })
    }

    /// Sends one request and reads the whole answer, up to `max_body` bytes:
    /// a longer body is an error rather than read truncated.
    pub async fn send(
        &self,
        method: Method,
        path: &str,
        query: &[(&str, String)],
        body: Option<Vec<u8>>,
        max_body: usize,
    ) -> Result<Response> {
        let mut req = self
            .http
            .request(method, format!("{}{}", self.base, path))
            .header(USER_AGENT, &self.user_agent);
        if !self.token.is_empty() {
            req = req.header(AUTHORIZATION, format!("Bearer {}", self.token));
        }
        if !query.is_empty() {
            req = req.query(query);
        }
        if let Some(b) = body {
            req = req.header(CONTENT_TYPE, "application/json").body(b);
        }
        let fut = async {
            let mut resp = req.send().await.map_err(|e| Error::Msg(chain(&e)))?;
            let status = resp.status().as_u16();
            let headers = resp.headers().clone();
            let mut body = Vec::new();
            while let Some(chunk) = resp.chunk().await.map_err(|e| Error::Msg(chain(&e)))? {
                if body.len() + chunk.len() > max_body {
                    return Err(Error::TooLarge(max_body));
                }
                body.extend_from_slice(&chunk);
            }
            Ok(Response {
                status,
                headers,
                body,
            })
        };
        tokio::select! {
            r = fut => r,
            _ = self.cancel.cancelled() => Err(Error::Interrupted),
        }
    }

    /// GET `path` and return its JSON answer, which must come with `200`.
    pub async fn get(&self, path: &str, query: &[(&str, String)]) -> Result<Value> {
        let r = self.send(Method::GET, path, query, None, MAX_JSON).await?;
        r.check(&[200])?;
        r.json()
    }

    /// Sends a JSON body and returns the JSON answer, which must come with one
    /// of `want`.
    pub async fn write<B: Serialize>(
        &self,
        method: Method,
        path: &str,
        body: &B,
        want: &[u16],
    ) -> Result<Value> {
        let body = serde_json::to_vec(body).map_err(|e| err!("cannot encode the request: {e}"))?;
        let r = self.send(method, path, &[], Some(body), MAX_JSON).await?;
        r.check(want)?;
        r.json()
    }

    /// DELETE `path`; the answer's body is not read.
    pub async fn delete(&self, path: &str) -> Result<()> {
        let r = self.send(Method::DELETE, path, &[], None, MAX_JSON).await?;
        r.check(&[200, 202, 204])
    }

    /// Collects every page of a list endpoint.
    pub async fn list(&self, path: &str, query: &[(&str, String)]) -> Result<Vec<Value>> {
        let mut all = Vec::new();
        let mut cursor: Option<String> = None;
        loop {
            let mut q: Vec<(&str, String)> = query.to_vec();
            q.push(("limit", PAGE_SIZE.to_string()));
            if let Some(c) = &cursor {
                q.push(("cursor", c.clone()));
            }
            let mut page = self.get(path, &q).await?;
            all.extend(take_items(&mut page, path)?);
            match page.get("next_cursor") {
                None | Some(Value::Null) => return Ok(all),
                Some(Value::String(s)) if s.is_empty() => return Ok(all),
                Some(Value::String(s)) => {
                    if uuid::Uuid::parse_str(s).is_err() {
                        return Err(err!(
                            "the API returned a next_cursor that is not a UUID: {s:?}"
                        ));
                    }
                    cursor = Some(s.clone());
                }
                Some(v) => {
                    return Err(err!(
                        "the API returned a next_cursor that is not a UUID: {v}"
                    ));
                }
            }
        }
    }
}

/// Takes the `items` of a list answer for `path`: missing or null is an
/// empty list.
pub fn take_items(page: &mut Value, path: &str) -> Result<Vec<Value>> {
    match page.get_mut("items").map(Value::take) {
        Some(Value::Array(items)) => Ok(items),
        Some(Value::Null) | None => Ok(Vec::new()),
        Some(_) => Err(err!(
            "the API answered a list for {path} whose items are not a list"
        )),
    }
}

/// The largest page the API serves, to keep round trips down.
const PAGE_SIZE: u32 = 100;

/// The most a JSON answer may hold.
const MAX_JSON: usize = 32 << 20;

/// An error and its causes, one after the other.
pub fn chain(e: &dyn std::error::Error) -> String {
    let mut s = e.to_string();
    let mut src = e.source();
    while let Some(c) = src {
        let cs = c.to_string();
        if !s.contains(&cs) {
            s.push_str(": ");
            s.push_str(&cs);
        }
        src = c.source();
    }
    s
}
