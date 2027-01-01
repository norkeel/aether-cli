//! The command cases of the Go CLI's cli_test.go, except the network ones.

use std::sync::Arc;

use serde_json::{Value, json};

use crate::fake::*;

#[tokio::test]
async fn auth_login_saves_token_and_only_org() {
    let mut h = Harness::new().await;
    h.stdin = format!("{TEST_TOKEN}\n");
    let r = h.run(&["auth", "login", "--with-token"]).await.ok();
    assert!(
        r.out.contains("Organization: Acme (acme)"),
        "stdout = {:?}",
        r.out
    );
    let f = h.saved();
    assert_eq!(f.token, TEST_TOKEN);
    assert_eq!(f.organization_id, h.api.org_id().to_string());
    require_private(&h.config_path());
    // The saved token now works without the environment variable.
    h.run(&["clusters", "list"]).await.ok();
}

#[tokio::test]
async fn auth_login_rejects_bad_token() {
    let mut h = Harness::new().await;
    h.stdin = "wrong\n".into();
    h.run(&["auth", "login"]).await.fails_with("not accepted");
    assert!(!h.config_path().exists(), "a rejected token was saved");
}

#[tokio::test]
async fn not_signed_in() {
    let h = Harness::new().await;
    h.run(&["clusters", "list"])
        .await
        .fails_with("norkeel auth login");
}

#[tokio::test]
async fn api_error_shows_request_id_and_hint() {
    let mut h = Harness::new().await;
    h.env.insert("NORKEEL_API_TOKEN".into(), "revoked".into());
    let r = h.run(&["regions"]).await.fails_with("request id: req-123");
    assert!(r.err.contains("expired or revoked"), "{:?}", r.err);
}

#[tokio::test]
async fn versions_need_no_token() {
    let h = Harness::new().await;
    let r = h.run(&["versions"]).await.ok();
    assert!(r.out.contains("1.33.4"), "{:?}", r.out);
}

#[tokio::test]
async fn clusters_list_json() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("web", false);
    let r = h.run(&["clusters", "list", "-o", "json"]).await.ok();
    let cs: Vec<Value> = serde_json::from_str(&r.out).unwrap();
    assert_eq!(cs.len(), 1);
    assert_eq!(cs[0]["name"], "web");
}

#[tokio::test]
async fn clusters_get_by_name() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", true);
    let r = h.run(&["clusters", "get", "web"]).await.ok();
    assert!(
        r.out.contains(&c.to_string()) && r.out.contains("public"),
        "{:?}",
        r.out
    );
    h.run(&["clusters", "get", "nope"])
        .await
        .fails_with(r#"no cluster named "nope""#);
}

#[tokio::test]
async fn clusters_create_wait() {
    let h = Harness::new().await.signed_in();
    let r = h
        .run(&[
            "clusters",
            "create",
            "api",
            "--region",
            "hel1",
            "--version",
            "1.33",
            "--wait",
        ])
        .await
        .ok();
    assert!(
        r.err.contains("cluster api: running") && r.out.contains("running"),
        "stdout {:?}, stderr {:?}",
        r.out,
        r.err
    );
    let req = h.api.body("POST", "/clusters").unwrap();
    assert!(
        req.get("public_endpoint").is_none() && req.get("plan").is_none(),
        "create sent public_endpoint/plan unasked: {req}"
    );
    assert_eq!(req["k8s_version"], "1.33");
}

#[tokio::test]
async fn clusters_delete_needs_confirmation() {
    let mut h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);

    h.run(&["clusters", "delete", "web"])
        .await
        .fails_with(r#"refusing to delete cluster "web" without --yes"#);
    assert_eq!(h.api.cluster(c).unwrap()["status"], "running");

    (h.terminal, h.stdin) = (true, "wrong\n".into());
    h.run(&["clusters", "delete", "web"])
        .await
        .fails_with("the name did not match; nothing was deleted");

    h.stdin = "web\n".into();
    let r = h.run(&["clusters", "delete", "web", "--wait"]).await.ok();
    assert!(
        r.err.starts_with(
            r#"This deletes cluster "web" and everything on it. Type its name to confirm: "#
        ) && r.err.contains("cluster web: deleted"),
        "{:?}",
        r.err
    );
    assert!(h.api.cluster(c).is_none(), "cluster still present");
}

#[tokio::test]
async fn kubeconfig_private_goes_through_api() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("priv", false);
    h.api.add_cluster("pub", true);

    let r = h.run(&["kubeconfig", "pub"]).await.ok();
    assert!(r.out.contains("# admin"), "{:?}", r.out);
    let r = h.run(&["kubeconfig", "pub", "--via-api"]).await.ok();
    assert!(r.out.contains("# proxy"), "{:?}", r.out);

    let path = h.dir.path().join("kc.yaml");
    let r = h
        .run(&["kubeconfig", "priv", "-f", path.to_str().unwrap()])
        .await
        .ok();
    assert!(r.err.contains("tok-1"), "{:?}", r.err);
    assert!(std::fs::read_to_string(&path).unwrap().contains("# proxy"));
    require_private(&path);
}

#[tokio::test]
async fn node_pool_scale_fixed_pool_moves_range() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.add_pool(c, "default", 2, 2, 2);
    h.api.add_pool(c, "burst", 1, 2, 5);

    h.run(&["nodepools", "scale", "default", "-c", "web", "--nodes", "4"])
        .await
        .ok();
    let p = h.api.pool(c, "default").unwrap();
    assert_eq!(
        (&p["min_nodes"], &p["desired_nodes"], &p["max_nodes"]),
        (&json!(4), &json!(4), &json!(4))
    );
    h.run(&["nodepools", "scale", "burst", "-c", "web", "--nodes", "3"])
        .await
        .ok();
    let p = h.api.pool(c, "burst").unwrap();
    assert_eq!(
        (&p["min_nodes"], &p["desired_nodes"], &p["max_nodes"]),
        (&json!(1), &json!(3), &json!(5))
    );
    h.run(&["nodepools", "scale", "burst", "-c", "web"])
        .await
        .fails_with("min-nodes");
    h.run(&["nodepools", "list"]).await.fails_with("cluster");
}

#[test]
fn parse_taint() {
    for (input, want) in [
        (
            "dedicated=gpu:NoSchedule",
            ("dedicated", Some("gpu"), "NoSchedule"),
        ),
        (
            "example.com/spot:NoExecute",
            ("example.com/spot", None, "NoExecute"),
        ),
        (
            "k=a:b:PreferNoSchedule",
            ("k", Some("a:b"), "PreferNoSchedule"),
        ),
        (
            "example.com/x=y:NoSchedule",
            ("example.com/x", Some("y"), "NoSchedule"),
        ),
        ("empty=:NoSchedule", ("empty", Some(""), "NoSchedule")),
    ] {
        let t = norkeel::cli::parse_taint(input).unwrap();
        assert_eq!(
            (t.key.as_str(), t.value.as_deref(), t.effect.as_str()),
            want,
            "{input}"
        );
    }
    for input in ["novalue", "k=v:Sometimes", ":NoSchedule"] {
        assert!(
            norkeel::cli::parse_taint(input).is_err(),
            "parse_taint({input:?}) accepted"
        );
    }
}

#[tokio::test]
async fn output_format_validated() {
    let h = Harness::new().await.signed_in();
    h.run(&["regions", "-o", "xml"])
        .await
        .fails_with("--output");
}

#[tokio::test]
async fn auth_status_with_org_id() {
    let mut h = Harness::new().await.signed_in();
    h.env
        .insert("NORKEEL_ORGANIZATION_ID".into(), h.api.org_id().to_string());
    let r = h.run(&["auth", "status"]).await.ok();
    assert!(
        r.out.contains("Acme (acme")
            && !r.out.contains(TEST_TOKEN)
            && r.out.contains(&format!("{MASKED_TEST_TOKEN} from ")),
        "{:?}",
        r.out
    );
    let r = h.run(&["auth", "status", "-o", "json"]).await.ok();
    let st: Value = serde_json::from_str(&r.out).unwrap();
    assert!(st["organization"].is_object(), "{st}");
}

#[tokio::test]
async fn saved_token_stays_with_its_endpoint() {
    let mut h = Harness::new().await;
    h.stdin = format!("{TEST_TOKEN}\n");
    h.run(&["auth", "login", "--with-token"]).await.ok();
    // Another endpoint must not receive the saved token.
    let other = FakeApi::start().await;
    h.env.insert("NORKEEL_ENDPOINT".into(), other.url.clone());
    h.run(&["clusters", "list"])
        .await
        .fails_with(&format!("the saved token is for {}", h.api.url));
    assert_eq!(
        other.request_count(),
        0,
        "requests reached the other endpoint"
    );
}

#[test]
fn version_reached() {
    for (observed, target, want) in [
        ("v1.34.2", "1.34", true),
        ("1.34.2", "1.34.2", true),
        ("v1.33.9", "1.34", false),
        ("v1.340.0", "1.34", false),
        ("", "1.34", false),
        ("1.34", "1.34", true),
        ("v1.34.0", "1.34.0", true),
        ("v1.34.1", "1.34.2", false),
        ("v", "1.34", false),
    ] {
        assert_eq!(
            norkeel::cli::version_reached(observed, target),
            want,
            "version_reached({observed:?}, {target:?})"
        );
    }
}

#[tokio::test]
async fn empty_list_is_json_array() {
    let h = Harness::new().await.signed_in();
    let r = h.run(&["clusters", "list", "-o", "json"]).await.ok();
    assert_eq!(r.out.trim(), "[]");
}

#[tokio::test]
async fn non_json_success_is_an_error() {
    let app = axum::Router::new()
        .fallback(|| async { ([("content-type", "text/html")], "<html>a web app</html>") });
    let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}", l.local_addr().unwrap());
    tokio::spawn(async move { axum::serve(l, app).await });
    let mut h = Harness::new().await.signed_in();
    h.env.insert("NORKEEL_ENDPOINT".into(), url);
    h.run(&["orgs", "list"])
        .await
        .fails_with("without a JSON body");
}

#[tokio::test]
async fn upgrade_wait_bare_minor_waits_for_the_change() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api
        .edit_cluster(c, |c| c["observed_kubernetes_version"] = json!("v1.33.2"));
    // The control plane never picks the upgrade up: it still runs the old
    // patch. A patch upgrade asked for as "1.33" has not happened then, so
    // the wait must not report it done.
    h.api.st().on_cluster_get = Some(Box::new(|c| {
        c["status"] = json!("running");
        c["observed_kubernetes_version"] = json!("v1.33.2");
    }));
    h.run(&[
        "clusters",
        "upgrade",
        "web",
        "--to",
        "1.33",
        "--wait",
        "--timeout",
        "50ms",
    ])
    .await
    .fails_with("gave up");
}

#[tokio::test]
async fn confirm_gives_up_on_interrupt() {
    let mut h = Harness::new().await.signed_in();
    h.api.add_cluster("web", false);
    h.terminal = true;
    h.stdin_blocks = true;
    let cancel = h.cancel.clone();
    tokio::spawn(async move {
        tokio::time::sleep(std::time::Duration::from_millis(200)).await;
        cancel.cancel();
    });
    let r = h
        .run(&["clusters", "delete", "web"])
        .await
        .fails_with("nothing was deleted");
    assert!(r.err.contains("interrupted"), "{:?}", r.err);
}

#[tokio::test]
async fn wait_timeout_must_be_positive() {
    let h = Harness::new().await.signed_in();
    h.run(&[
        "clusters",
        "create",
        "api",
        "--region",
        "hel1",
        "--version",
        "1.33",
        "--wait",
        "--timeout",
        "0s",
    ])
    .await
    .fails_with("--timeout must be positive");
    assert_eq!(h.api.request_count(), 0);
}

#[test]
fn mask_token_shows_little_of_short_tokens() {
    for (tok, want) in [
        ("short".to_string(), "****"),
        ("norkeel_abcdefgh".into(), "****"),
        ("x".repeat(80), "****"),
        (
            format!("norkeel_{}", "ab12".repeat(16)),
            "norkeel_ab12ab12…",
        ),
        (format!("aether_{}", "0f".repeat(32)), "aether_0f0f0f0f…"),
        // Not the minted form: a secret before the first underscore, or
        // non-hex after it (a JWT's base64url can hold "_").
        (format!("{}_{}", "s".repeat(40), "ab".repeat(20)), "****"),
        (
            format!("eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0_{}", "Zz-9".repeat(10)),
            "****",
        ),
        (format!("norkeel_{}", "é".repeat(32)), "****"),
    ] {
        assert_eq!(norkeel::cli::mask_token(&tok), want, "mask_token({tok:?})");
    }
}

#[tokio::test]
async fn suspended_pool() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.add_pool(c, "default", 1, 1, 1);
    h.api.edit_pool(c, "default", |p| {
        p["suspended_at"] = json!("2026-12-01T10:00:00.123Z")
    });

    // scale refuses up front, as the API would with 409 pool_suspended.
    let r = h
        .run(&["nodepools", "scale", "default", "-c", "web", "--nodes", "2"])
        .await
        .fails_with("suspended for an unpaid invoice");
    assert!(r.err.contains("since 2026-12-01T10:00:00Z"), "{:?}", r.err);
    assert_eq!(h.api.pool(c, "default").unwrap()["desired_nodes"], 1);

    // A pool suspended while a --wait runs ends the wait at once.
    h.api.st().on_pool_get = Some(Box::new(|p| {
        p["suspended_at"] = json!("2026-12-01T10:00:00Z")
    }));
    let mut args = vec![
        "nodepools",
        "create",
        "extra",
        "-c",
        "web",
        "--wait",
        "--timeout",
        "5s",
    ];
    args.extend(POOL_SIZE_FLAGS);
    h.run(&args)
        .await
        .fails_with("suspended for an unpaid invoice");
}

#[tokio::test]
async fn read_token_gives_up_on_cancel() {
    let mut h = Harness::new().await;
    for terminal in [false, true] {
        h.terminal = terminal;
        h.stdin_blocks = true;
        h.secret = None;
        h.cancel = tokio_util::sync::CancellationToken::new();
        let cancel = h.cancel.clone();
        tokio::spawn(async move {
            tokio::time::sleep(std::time::Duration::from_millis(100)).await;
            cancel.cancel();
        });
        h.run(&["auth", "login"]).await.fails_with("interrupted");
        assert!(!h.config_path().exists());
    }
    // A secret prompt that fails reports its error.
    h.secret = Some(Arc::new(|| Err("cannot read the terminal: boom".into())));
    h.cancel = tokio_util::sync::CancellationToken::new();
    h.run(&["auth", "login"]).await.fails_with("boom");
}
