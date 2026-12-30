//! The cases of the Go CLI's root_test.go.

use std::time::Duration;

use serde_json::json;

use crate::fake::*;

#[tokio::test]
async fn version_and_exit_codes() {
    let h = Harness::new().await;
    let r = h.run(&["--version"]).await.ok();
    assert_eq!(r.out, format!("norkeel {}\n", norkeel::VERSION));
    let r = h.run(&["frobnicate"]).await;
    assert!(r.code == 1 && r.err.contains("frobnicate"), "{r:?}");
}

#[tokio::test]
async fn help_lists_every_command() {
    let h = Harness::new().await;
    let r = h.run(&["--help"]).await.ok();
    for c in [
        "auth",
        "orgs",
        "regions",
        "versions",
        "clusters",
        "nodepools",
        "network",
        "kubeconfig",
    ] {
        assert!(
            r.out.contains(&format!("  {c} ")),
            "help misses {c}:\n{}",
            r.out
        );
    }
}

// The harness gives every --wait a short --timeout, so no other test runs on
// the default: a default that is not positive would refuse every --wait
// given without --timeout, and nothing else would notice.
#[tokio::test]
async fn wait_default_timeout() {
    let h = Harness::new().await;
    for (group, cmd, default) in [
        ("clusters", "create", "30m0s"),
        ("clusters", "upgrade", "2h0m0s"),
        ("clusters", "delete", "30m0s"),
        ("nodepools", "create", "30m0s"),
        ("nodepools", "scale", "30m0s"),
        ("nodepools", "delete", "30m0s"),
    ] {
        let r = h.run(&[group, cmd, "-h"]).await.ok();
        assert!(
            squash(&r.out).contains(&format!("how long --wait waits [default: {default}]")),
            "{group} {cmd}: {}",
            r.out
        );
    }
}

#[tokio::test]
async fn poll_gives_up_after_timeout_even_when_a_request_hangs() {
    let h = Harness::new().await.signed_in();
    // The organization lookup and the create are answered; every read after
    // them hangs past the wait's deadline.
    h.api.st().slow_after = Some((2, Duration::from_secs(5)));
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
        "20ms",
    ])
    .await
    .fails_with("gave up waiting for cluster api after 20ms");
}

#[tokio::test]
async fn poll_returns_step_errors() {
    let h = Harness::new().await.signed_in();
    h.api.fail("GET /api/v1/organizations/*/clusters/*", 500);
    h.run(&[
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
    .fails_with("injected failure (500 injected)");
}

#[tokio::test]
async fn poll_stops_when_cancelled() {
    let h = Harness::new().await.signed_in();
    h.api.st().on_cluster_get = Some(Box::new(|c| c["status"] = json!("provisioning")));
    let cancel = h.cancel.clone();
    tokio::spawn(async move {
        tokio::time::sleep(Duration::from_millis(100)).await;
        cancel.cancel();
    });
    let r = h
        .run(&["clusters", "create", "api", "--region", "hel1", "--version", "1.33", "--wait"])
        .await
        .fails_with(r#"stopped waiting for cluster api (last status "provisioning"); the operation goes on in the background"#);
    assert!(r.err.contains("cluster api: provisioning\n"), "{:?}", r.err);
}

#[tokio::test]
async fn kubeconfig_errors() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("priv", false);

    h.api.fail(
        "GET /api/v1/organizations/*/clusters/*/proxy-kubeconfig",
        409,
    );
    h.run(&["kubeconfig", "priv"])
        .await
        .fails_with("injected failure (409 injected)");

    h.api.st().kubeconfig_body = Some(Vec::new());
    h.run(&["kubeconfig", "priv"])
        .await
        .fails_with("the API returned an empty kubeconfig for priv");

    h.api.st().kubeconfig_body = None;
    let missing = h
        .dir
        .path()
        .join("no")
        .join("such")
        .join("dir")
        .join("kc.yaml");
    let r = h
        .run(&["kubeconfig", "priv", "-f", missing.to_str().unwrap()])
        .await;
    assert_ne!(r.code, 0, "saving into a missing directory succeeded");
}

#[tokio::test]
async fn kubeconfig_prints_to_stdout() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("priv", false);
    let r = h.run(&["kubeconfig", "priv"]).await.ok();
    assert_eq!(r.out, "kind: Config\n# proxy\n");
    assert!(r.err.contains("Minted token tok-1"), "{:?}", r.err);
}

#[tokio::test]
async fn kubeconfig_overwrites_existing_file_privately() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("pub", true);
    let path = h.dir.path().join("kc.yaml");
    std::fs::write(&path, "old").unwrap();
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o644)).unwrap();
    }
    let r = h
        .run(&["kubeconfig", "pub", "-f", path.to_str().unwrap()])
        .await
        .ok();
    assert!(!r.err.contains("Minted token"), "{:?}", r.err);
    assert_eq!(
        std::fs::read_to_string(&path).unwrap(),
        "kind: Config\n# admin\n"
    );
    require_private(&path);
}

#[tokio::test]
async fn kubeconfig_oversize_refused() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("priv", false);
    h.api.st().kubeconfig_body = Some(vec![b'x'; (1 << 20) + 1]);
    let path = h.dir.path().join("kc.yaml");
    h.run(&["kubeconfig", "priv", "-f", path.to_str().unwrap()])
        .await
        .fails_with("larger than 1048576 bytes");
    assert!(!path.exists(), "a truncated kubeconfig was saved");
    // Exactly at the cap is accepted.
    h.api.st().kubeconfig_body = Some(vec![b'x'; 1 << 20]);
    h.run(&["kubeconfig", "priv", "-f", path.to_str().unwrap()])
        .await
        .ok();
}
