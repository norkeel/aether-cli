//! The API client against small local servers: what it sends, which
//! endpoints and redirects it refuses, and how it reads error answers.

use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};

use axum::Router;
use axum::http::{HeaderMap, StatusCode, Uri, header};
use axum::response::{IntoResponse, Redirect, Response as AxResponse};
use norkeel::api::{Client, Response, endpoint_is_safe};
use norkeel::error::{ApiError, Error};
use norkeel::models::ValidationError;
use tokio_util::sync::CancellationToken;
use url::Url;

/// Serves `app` on a loopback port and returns its base URL.
async fn serve(app: Router) -> String {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(async move { axum::serve(listener, app).await.unwrap() });
    format!("http://{addr}")
}

fn client(endpoint: &str, token: &str) -> Client {
    Client::new(endpoint, token, "ua", CancellationToken::new()).unwrap()
}

fn items() -> AxResponse {
    (
        [(header::CONTENT_TYPE, "application/json")],
        r#"{"items":[]}"#,
    )
        .into_response()
}

#[test]
fn endpoint_is_safe_table() {
    for (raw, want) in [
        ("https://api.norkeel.com", true),
        ("http://localhost:8080", true),
        ("http://127.0.0.1:8080", true),
        ("http://[::1]:8080", true),
        ("http://[::ffff:127.0.0.1]:8080", true),
        ("http://api.norkeel.com", false),
        ("http://10.0.0.1", false),
        ("ftp://api.norkeel.com", false),
        ("http://localhost.evil.com", false),
    ] {
        let u = Url::parse(raw).unwrap();
        assert_eq!(endpoint_is_safe(&u), want, "{raw}");
    }
    // Go's url.Parse accepts "https://" with an empty host; the url crate
    // refuses it, so New must too.
    assert!(Url::parse("https://").is_err());
}

#[test]
fn new_rejects_cleartext_and_bad_urls() {
    for raw in [
        "http://api.norkeel.com",
        "://no-scheme",
        "https://",
        "api.norkeel.com",
        "ftp://api.norkeel.com",
    ] {
        assert!(
            Client::new(raw, "t", "ua", CancellationToken::new()).is_err(),
            "{raw} accepted"
        );
    }
    let e = Client::new(
        "http://api.norkeel.com",
        "t",
        "ua",
        CancellationToken::new(),
    )
    .err()
    .unwrap();
    assert!(e.to_string().contains("cleartext"), "{e}");
}

#[tokio::test]
async fn redirect_to_cleartext_refused() {
    let leaked = Arc::new(AtomicUsize::new(0));
    let l = leaked.clone();
    let app = Router::new().fallback(move |uri: Uri| {
        let l = l.clone();
        async move {
            if uri.path() == "/api/v1/regions" {
                return Redirect::to("http://example.invalid/api/v1/regions").into_response();
            }
            l.fetch_add(1, Ordering::SeqCst);
            items()
        }
    });
    let base = serve(app).await;
    let e = client(&base, "secret")
        .get("/api/v1/regions", &[])
        .await
        .unwrap_err();
    assert!(e.to_string().contains("cleartext"), "{e}");
    assert_eq!(
        leaked.load(Ordering::SeqCst),
        0,
        "the redirect was followed"
    );
}

#[tokio::test]
async fn sends_token_and_user_agent_and_strips_trailing_slash() {
    let seen: Arc<Mutex<Vec<(String, String, String)>>> = Arc::default();
    let s = seen.clone();
    let app = Router::new().fallback(move |uri: Uri, h: HeaderMap| {
        let s = s.clone();
        async move {
            let get = |k| {
                h.get(k)
                    .and_then(|v| v.to_str().ok())
                    .unwrap_or("")
                    .to_string()
            };
            s.lock().unwrap().push((
                uri.path().to_string(),
                get(header::AUTHORIZATION),
                get(header::USER_AGENT),
            ));
            items()
        }
    });
    let base = serve(app).await;
    for token in ["secret", ""] {
        let c = Client::new(
            &format!("{base}/"),
            token,
            "norkeel-cli/test",
            CancellationToken::new(),
        )
        .unwrap();
        c.get("/api/v1/k8s-versions", &[]).await.unwrap();
    }
    let seen = seen.lock().unwrap();
    assert_eq!(
        seen[0],
        (
            "/api/v1/k8s-versions".into(),
            "Bearer secret".into(),
            "norkeel-cli/test".into()
        )
    );
    assert_eq!(
        seen[1].0, "/api/v1/k8s-versions",
        "the trailing slash of the endpoint was kept"
    );
    assert_eq!(seen[1].1, "", "an empty token was sent");
}

#[tokio::test]
async fn redirects_followed_within_limit() {
    // 1 + 8 redirects: 9, the most a request may follow (10 requests).
    let hops = Arc::new(AtomicUsize::new(0));
    let h = hops.clone();
    let app = Router::new().fallback(move |uri: Uri| {
        let h = h.clone();
        async move {
            if uri.path() == "/api/v1/regions" || h.fetch_add(1, Ordering::SeqCst) + 1 < 9 {
                return Redirect::to("/hop").into_response();
            }
            items()
        }
    });
    let base = serve(app).await;
    client(&base, "t")
        .get("/api/v1/regions", &[])
        .await
        .unwrap();

    // An endless loop stops after 10 requests.
    let served = Arc::new(AtomicUsize::new(0));
    let s = served.clone();
    let app = Router::new().fallback(move || {
        let s = s.clone();
        async move {
            s.fetch_add(1, Ordering::SeqCst);
            Redirect::to("/again")
        }
    });
    let base = serve(app).await;
    let e = client(&base, "t")
        .get("/api/v1/regions", &[])
        .await
        .unwrap_err();
    assert!(e.to_string().contains("stopped after 10 redirects"), "{e}");
    assert_eq!(served.load(Ordering::SeqCst), 10);
}

#[tokio::test]
async fn oversized_answer_is_an_error() {
    let app = Router::new().fallback(|| async { "x".repeat(2048) });
    let base = serve(app).await;
    let e = client(&base, "t")
        .send(reqwest::Method::GET, "/big", &[], None, 1024)
        .await
        .err()
        .unwrap();
    assert!(matches!(e, Error::TooLarge(1024)), "{e}");
}

#[tokio::test]
async fn cancel_interrupts_the_request_in_flight() {
    let app = Router::new().fallback(|| async {
        tokio::time::sleep(std::time::Duration::from_secs(30)).await;
        items()
    });
    let base = serve(app).await;
    let cancel = CancellationToken::new();
    let c = Client::new(&base, "t", "ua", cancel.clone()).unwrap();
    tokio::spawn(async move {
        tokio::time::sleep(std::time::Duration::from_millis(100)).await;
        cancel.cancel();
    });
    let e = c.get("/slow", &[]).await.unwrap_err();
    assert!(matches!(e, Error::Interrupted), "{e}");
}

#[tokio::test]
async fn non_json_answer_says_so() {
    let app = Router::new()
        .fallback(|| async { ([(header::CONTENT_TYPE, "text/html")], "<html></html>") });
    let base = serve(app).await;
    let e = client(&base, "t").get("/x", &[]).await.unwrap_err();
    assert!(e.to_string().contains("without a JSON body"), "{e}");
}

#[tokio::test]
async fn list_follows_cursors_and_refuses_bad_ones() {
    let cursor = uuid::Uuid::new_v4().to_string();
    let c2 = cursor.clone();
    let app = Router::new().fallback(move |uri: Uri| {
        let c2 = c2.clone();
        async move {
            let q = uri.query().unwrap_or("");
            assert!(q.contains("limit=100"), "{q}");
            let body = if uri.path() == "/bad" {
                r#"{"items":[1],"next_cursor":"../x"}"#.to_string()
            } else if q.contains(&format!("cursor={c2}")) {
                r#"{"items":[2,3],"next_cursor":""}"#.to_string()
            } else {
                format!(r#"{{"items":[1],"next_cursor":"{c2}"}}"#)
            };
            ([(header::CONTENT_TYPE, "application/json")], body)
        }
    });
    let base = serve(app).await;
    let c = client(&base, "t");
    let all = c.list("/ok", &[]).await.unwrap();
    assert_eq!(all, vec![1, 2, 3]);
    let e = c.list("/bad", &[]).await.unwrap_err();
    assert!(e.to_string().contains("not a UUID"), "{e}");
}

fn response(status: u16, request_id: &str, body: &str) -> Response {
    let mut headers = reqwest::header::HeaderMap::new();
    if !request_id.is_empty() {
        headers.insert("x-request-id", request_id.parse().unwrap());
    }
    Response {
        status,
        headers,
        body: body.as_bytes().to_vec(),
    }
}

#[test]
fn check_parses_error_body() {
    let r = response(
        422,
        "r1",
        r#"{"error":{"code":"validation_error","message":"bad input","details":[{"field":"name","code":"invalid","message":"too long"}]}}"#,
    );
    let e = r.check(&[200]).unwrap_err().to_string();
    for want in [
        "bad input",
        "422 validation_error",
        "name: too long",
        "request id: r1",
    ] {
        assert!(e.contains(want), "{e:?} missing {want:?}");
    }
    assert!(response(202, "", "").check(&[200, 202]).is_ok());
}

#[test]
fn check_bodies() {
    for (body, want) in [
        (
            "  upstream timeout \n".to_string(),
            "upstream timeout (HTTP 500)",
        ),
        (
            "<html><body>Bad gateway</body></html>".to_string(),
            "Internal Server Error (HTTP 500)",
        ),
        ("x".repeat(300), "Internal Server Error (HTTP 500)"),
        (String::new(), "Internal Server Error (HTTP 500)"),
        (
            r#"{"error":{"code":"internal","message":""}}"#.to_string(),
            "Internal Server Error (500 internal)",
        ),
    ] {
        let e = response(500, "", &body)
            .check(&[200])
            .unwrap_err()
            .to_string();
        assert!(
            e.starts_with(want),
            "body {body:.20?}: {e:?}, want {want:?}"
        );
    }
}

#[test]
fn error_messages() {
    let api = |status, code: &str, message: &str, request_id: &str| ApiError {
        status,
        code: code.into(),
        message: message.into(),
        request_id: request_id.into(),
        ..Default::default()
    };
    for (e, want) in [
        (
            api(401, "unauthorized", "invalid token", ""),
            vec!["invalid token (401 unauthorized)", "norkeel auth login"],
        ),
        (
            api(403, "forbidden", "", ""),
            vec![
                "Forbidden (403 forbidden)",
                "token's role does not allow this",
            ],
        ),
        (api(502, "", "", ""), vec!["Bad Gateway (HTTP 502)"]),
        (
            api(409, "", "busy", "r9"),
            vec!["busy (HTTP 409)", "request id: r9"],
        ),
    ] {
        let got = e.to_string();
        for w in want {
            assert!(got.contains(w), "{e:?}: {got:?} missing {w:?}");
        }
        if e.status != 401 {
            assert!(
                !got.contains("auth login"),
                "{} carries the 401 hint: {got:?}",
                e.status
            );
        }
    }
    let with_fields = ApiError {
        status: 422,
        fields: vec![ValidationError {
            field: "name".into(),
            code: "invalid".into(),
            message: "too long".into(),
        }],
        ..Default::default()
    };
    assert!(with_fields.to_string().contains("\n  name: too long"));
}

#[test]
fn is_not_found() {
    let e = |status| {
        Error::Api(ApiError {
            status,
            ..Default::default()
        })
    };
    assert!(e(404).is_not_found());
    assert!(!e(410).is_not_found());
    assert!(!Error::Msg("404".into()).is_not_found());
    assert!(!Error::Interrupted.is_not_found());
}

#[tokio::test]
async fn delete_accepts_no_content() {
    let app = Router::new().fallback(|| async { StatusCode::NO_CONTENT });
    let base = serve(app).await;
    client(&base, "t").delete("/x").await.unwrap();
}
