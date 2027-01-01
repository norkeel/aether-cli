//! The cases of the Go CLI's clusters_test.go.

use std::sync::{Arc, Mutex};

use serde_json::{Value, json};
use uuid::Uuid;

use crate::fake::*;

fn machine(name: &str, status: &str, version: &str) -> Value {
    json!({"name": name, "status": status, "k8s_version": version})
}

#[tokio::test]
async fn clusters_list_table_and_status_filter() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("web", true);
    let db = h.api.add_cluster("db", false);
    h.api.edit_cluster(db, |c| {
        c["status"] = json!("degraded");
        c["plan_slug"] = json!("starter");
    });
    let r = h.run(&["clusters", "list"]).await.ok();
    // Rows come in the API's order (by name in the fake); columns after the
    // id are NAME REGION VERSION STATUS ENDPOINT PLAN.
    assert_eq!(
        table_rows(&r.out),
        [
            "db hel1 1.33 degraded private starter",
            "web hel1 1.33 running public custom"
        ]
    );

    let r = h
        .run(&["clusters", "list", "--status", "degraded"])
        .await
        .ok();
    assert!(
        !r.out.contains("web") && r.out.contains("db"),
        "{:?}",
        r.out
    );
    assert!(
        h.api
            .query("/clusters")
            .unwrap_or_default()
            .contains("status=degraded")
    );
}

#[tokio::test]
async fn clusters_get_by_id_and_ambiguous_name() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.edit_cluster(c, |c| {
        c["status_message"] = json!("waiting for nodes");
        c["endpoint"] = json!("https://10.0.0.1:6443");
    });
    let r = h.run(&["clusters", "get", &c.to_string()]).await.ok();
    for want in [
        "Name: web",
        "Status message: waiting for nodes",
        "API endpoint: private",
        "Server: https://10.0.0.1:6443",
        "Plan: custom (billed per resource)",
        "Created: 1970-01-01T00:00:00Z",
    ] {
        assert!(
            squash(&r.out).contains(want),
            "stdout missing {want:?}:\n{}",
            r.out
        );
    }
    assert!(
        h.api.query("/clusters").is_none(),
        "get by id listed clusters"
    );

    h.run(&["clusters", "get", &uuid::Uuid::new_v4().to_string()])
        .await
        .fails_with("cluster not found (404 not_found)");

    h.api.add_cluster("web", true);
    h.run(&["clusters", "get", "web"])
        .await
        .fails_with(r#"2 clusters are named "web"; use the cluster id"#);
}

#[tokio::test]
async fn clusters_create_sends_plan_and_public_endpoint() {
    let h = Harness::new().await.signed_in();
    let r = h
        .run(&[
            "clusters",
            "create",
            "api",
            "--region",
            "hel1",
            "--version",
            "1.34",
            "--plan",
            "starter",
            "--public-endpoint",
            "-o",
            "json",
        ])
        .await
        .ok();
    assert!(r.err.contains("Cluster api accepted (id "), "{:?}", r.err);
    let cl: Value = serde_json::from_str(&r.out).unwrap();
    assert_eq!(
        cl["status"], "provisioning",
        "without --wait the accepted cluster is printed"
    );
    let req = h.api.body("POST", "/clusters").unwrap();
    assert_eq!(
        req,
        json!({"name": "api", "region": "hel1", "k8s_version": "1.34", "plan": "starter", "public_endpoint": true})
    );

    h.run(&["clusters", "create", "x", "--region", "hel1"])
        .await
        .fails_with("--version");
}

#[tokio::test]
async fn clusters_create_wait_fails_when_cluster_fails() {
    let h = Harness::new().await.signed_in();
    h.api.st().on_cluster_get = Some(Box::new(|c| {
        c["status"] = json!("failed");
        c["status_message"] = json!("no capacity in hel1");
    }));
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
    .fails_with("cluster api is failed: no capacity in hel1");
}

#[tokio::test]
async fn clusters_create_wait_times_out() {
    let h = Harness::new().await.signed_in();
    h.api.st().on_cluster_get = Some(Box::new(|c| c["status"] = json!("provisioning")));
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
            "--timeout",
            "500ms",
        ])
        .await
        .fails_with(r#"gave up waiting for cluster api after 500ms (last status "provisioning")"#);
    // The status is printed once, not on every poll.
    assert_eq!(
        r.err.matches("cluster api: provisioning").count(),
        1,
        "{:?}",
        r.err
    );
}

#[tokio::test]
async fn clusters_upgrade_wait() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    let r = h
        .run(&["clusters", "upgrade", "web", "--to", "1.34", "--wait"])
        .await
        .ok();
    for want in [
        "Upgrade of web to 1.34 accepted.",
        "Warning: some node pools were not updated yet: pool burst is suspended",
        "cluster web: upgrading",
        "cluster web: running",
    ] {
        assert!(r.err.contains(want), "stderr missing {want:?}: {:?}", r.err);
    }
    assert!(squash(&r.out).contains("Version: 1.34"), "{:?}", r.out);
    assert_eq!(
        h.api
            .body("POST", &format!("/clusters/{c}/upgrade"))
            .unwrap(),
        json!({"target_version": "1.34"})
    );
}

// The cluster reads running again once its control plane has rolled; the
// nodes roll after it. The wait goes on until every node is Ready on the
// control plane's version and the old ones are gone.
#[tokio::test]
async fn clusters_upgrade_waits_for_nodes() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.add_pool(c, "default", 1, 1, 3);
    h.api.add_pool(c, "burst", 0, 0, 0);
    h.api.edit_pool(c, "burst", |p| {
        p["suspended_at"] = json!("2026-12-01T00:00:00Z")
    });
    let reads = Arc::new(Mutex::new(0));
    let n = reads.clone();
    h.api.st().on_machines = Some(Box::new(move |st, p, ms| {
        if p["name"] != "default" {
            st.errors.push(format!(
                "machines of the suspended pool {} were read",
                p["name"]
            ));
        }
        let mut reads = n.lock().unwrap();
        *reads += 1;
        match *reads {
            // The roll has not started; the next read finds Kubernetes unreadable.
            1 => {
                st.fail.insert(
                    "GET /api/v1/organizations/*/clusters/*/nodepools/*/machines".into(),
                    502,
                );
                vec![machine("old", "Ready", "v1.33.2")]
            }
            // A surge node comes up.
            2 => vec![
                machine("old", "Ready", "v1.33.2"),
                json!({"name": "new", "status": "Provisioning", "k8s_version": ""}),
            ],
            // The old node drains.
            3 => vec![
                machine("old", "Deleting", "v1.33.2"),
                machine("new", "Ready", "v1.34.1"),
            ],
            _ => ms,
        }
    }));
    let r = h
        .run(&[
            "clusters",
            "upgrade",
            "web",
            "--to",
            "1.34",
            "--wait",
            "--timeout",
            "10s",
        ])
        .await
        .ok();
    let want = "cluster web: running\nnodes of web: 0/1 nodes ready on the new version\nnodes of web: machine list unavailable, retrying\nnodes of web: 0/2 nodes ready on the new version\nnodes of web: 1/2 nodes ready on the new version\nnodes of web: 1/1 nodes ready on the new version\n";
    assert!(
        r.err.contains(want),
        "stderr = {:?}, want it to hold {want:?}",
        r.err
    );
    assert_eq!(*reads.lock().unwrap(), 4, "machines read count");
}

// A machine list the API cannot serve for a moment (503) or a pool that went
// away after it was listed (404) does not end the wait.
#[tokio::test]
async fn clusters_upgrade_wait_retries_machine_list() {
    for (status, code) in [
        ("machine list unavailable, retrying", 503),
        ("node pool default went away, listing again", 404),
    ] {
        let h = Harness::new().await.signed_in();
        let c = h.api.add_cluster("web", false);
        h.api.add_pool(c, "default", 1, 1, 1);
        h.api.fail(
            "GET /api/v1/organizations/*/clusters/*/nodepools/*/machines",
            code,
        );
        let r = h
            .run(&[
                "clusters",
                "upgrade",
                "web",
                "--to",
                "1.34",
                "--wait",
                "--timeout",
                "10s",
            ])
            .await
            .ok();
        let want =
            format!("nodes of web: {status}\nnodes of web: 1/1 nodes ready on the new version\n");
        assert!(
            r.err.contains(&want),
            "{code}: stderr {:?}, want it to hold {want:?}",
            r.err
        );
    }
}

// A cluster deleted while its nodes roll ends the wait: its pools all read
// deleting and are skipped, which must not count as every node done.
#[tokio::test]
async fn clusters_upgrade_wait_stops_when_cluster_deleted() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.add_pool(c, "default", 1, 1, 1);
    h.api.st().on_machines = Some(Box::new(move |st, _, _| {
        st.clusters.get_mut(&c).unwrap()["status"] = json!("deleting");
        for p in st.pools.get_mut(&c).unwrap() {
            p["status"] = json!("deleting");
        }
        st.gets_until_gone.insert(c, 5);
        vec![machine("old", "Ready", "v1.33.2")]
    }));
    h.run(&[
        "clusters",
        "upgrade",
        "web",
        "--to",
        "1.34",
        "--wait",
        "--timeout",
        "10s",
    ])
    .await
    .fails_with("cluster web is deleting");
}

#[tokio::test]
async fn clusters_upgrade_wait_without_observed_version() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("web", false);
    // An API that never reports the observed version: once the cluster left
    // running and came back, the upgrade counts as done. The first read
    // still finds it running, as before the operator picks the upgrade up;
    // that read must not end the wait.
    let mut gets = 0;
    h.api.st().on_cluster_get = Some(Box::new(move |c| {
        gets += 1;
        c.as_object_mut()
            .unwrap()
            .remove("observed_kubernetes_version");
        c["status"] = json!(if gets == 2 { "upgrading" } else { "running" });
    }));
    let r = h
        .run(&[
            "clusters",
            "upgrade",
            "web",
            "--to",
            "1.34",
            "--wait",
            "--timeout",
            "10s",
        ])
        .await
        .ok();
    assert!(
        r.err
            .contains("cluster web: running\ncluster web: upgrading\ncluster web: running\n"),
        "the wait ended before the cluster left running: {:?}",
        r.err
    );
}

#[tokio::test]
async fn clusters_upgrade_errors() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("web", false);
    h.api
        .fail("POST /api/v1/organizations/*/clusters/*/upgrade", 422);
    h.run(&["clusters", "upgrade", "web", "--to", "1.99"])
        .await
        .fails_with("injected failure (422 injected)");
    h.run(&["clusters", "upgrade", "web"])
        .await
        .fails_with("--to");
    h.run(&["clusters", "upgrade", "nope", "--to", "1.34"])
        .await
        .fails_with(r#"no cluster named "nope""#);
}

#[tokio::test]
async fn clusters_upgrade_wait_fails_when_degraded() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("web", false);
    h.api.st().on_cluster_get = Some(Box::new(|c| {
        c["status"] = json!("degraded");
        c["status_message"] = json!("etcd quorum lost");
    }));
    h.run(&["clusters", "upgrade", "web", "--to", "1.34", "--wait"])
        .await
        .fails_with("is degraded: etcd quorum lost");
}

#[tokio::test]
async fn clusters_delete_with_yes() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    let r = h.run(&["clusters", "delete", "web", "--yes"]).await.ok();
    assert!(
        r.out.is_empty() && r.err.contains("Cluster web is being deleted."),
        "{r:?}"
    );
    assert_eq!(h.api.cluster(c).unwrap()["status"], "deleting");
}

#[tokio::test]
async fn clusters_delete_wait_stops_on_failed_teardown() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("web", false);
    h.api.st().on_cluster_get = Some(Box::new(|c| {
        c["status"] = json!("failed");
        c["status_message"] = json!("volumes still attached");
    }));
    h.run(&["clusters", "delete", "web", "-y", "--wait"])
        .await
        .fails_with("cluster web is failed: volumes still attached");
}

/// What the fake answers a rotation with, and a read once it is done.
fn rotation(state: &str) -> Value {
    json!({"state": state, "requested_at": "2027-01-01T04:00:00.25Z", "download_ready": state == "done"})
}

/// How stderr tells a public cluster's user to download the new kubeconfig.
const DOWNLOAD_HINT: &str = "norkeel kubeconfig ";

/// The body of the rotation a command asked for, if it asked for one.
fn rotation_sent(h: &Harness, cluster: Uuid) -> Option<Value> {
    h.api
        .body("POST", &format!("/clusters/{cluster}/kubeconfig/rotation"))
}

// Without --wait the command asks for the rotation and shows the API's answer.
#[tokio::test]
async fn clusters_rotate_kubeconfig_with_yes() {
    let h = Harness::new().await.signed_in();
    let web = h.api.add_cluster("web", true);
    let db = h.api.add_cluster("db", true);
    for yes in ["--yes", "-y"] {
        h.api.st().bodies.clear();
        let r = h
            .run(&["clusters", "rotate-kubeconfig", "web", yes])
            .await
            .ok();
        assert_eq!(rotation_sent(&h, web), Some(json!({})), "{yes}");
        assert_eq!(
            squash(&r.out),
            "State: rotating\nRequested: 2027-01-01T04:00:00Z\n"
        );
        assert!(
            r.err
                .starts_with("Rotation of the kubeconfig of web accepted.\n")
                && r.err.ends_with(": norkeel kubeconfig web -f FILE\n"),
            "{:?}",
            r.err
        );
    }
    assert_eq!(rotation_sent(&h, db), None, "another cluster was rotated");
    assert_eq!(
        h.api.query(&format!("/clusters/{web}/kubeconfig/rotation")),
        None,
        "the state was read without --wait"
    );
}

// -o json prints the API's own answer, also the fields the table leaves out:
// the last one read with --wait. Everything else goes to stderr.
#[tokio::test]
async fn clusters_rotate_kubeconfig_json() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("web", true);
    let args = [
        "clusters",
        "rotate-kubeconfig",
        "web",
        "--yes",
        "-o",
        "json",
        "--wait",
    ];
    for (args, state) in [(&args[..6], "rotating"), (&args[..], "done")] {
        let r = h.run(args).await.ok();
        let got: Value = serde_json::from_str(&r.out).unwrap();
        assert_eq!(got, rotation(state), "{args:?}");
    }
}

#[tokio::test]
async fn clusters_rotate_kubeconfig_needs_confirmation() {
    let mut h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    let id = c.to_string();

    let r = h
        .run(&["clusters", "rotate-kubeconfig", "web"])
        .await
        .fails_with(
            r#"refusing to rotate the kubeconfig of cluster "web" without --yes (standard input is not a terminal)"#,
        );
    assert!(!r.err.contains("Type its name"), "{:?}", r.err);

    h.terminal = true;
    // The name is asked for also when the cluster was given by its id.
    for (cluster, typed) in [
        ("web", "wrong\n"),
        ("web", "y\n"),
        ("web", "\n"),
        ("web", ""),
        (&id, &id),
    ] {
        h.stdin = typed.into();
        let r = h
            .run(&["clusters", "rotate-kubeconfig", cluster])
            .await
            .fails_with("the name did not match; the kubeconfig was not rotated");
        assert!(r.out.is_empty(), "{typed:?}: {:?}", r.out);
    }
    assert_eq!(rotation_sent(&h, c), None, "rotated without confirmation");

    for cluster in ["web", &id] {
        h.api.st().bodies.clear();
        h.stdin = "web\n".into();
        let r = h
            .run(&["clusters", "rotate-kubeconfig", cluster])
            .await
            .ok();
        assert!(
            r.err
                .starts_with(r#"Every admin kubeconfig of cluster "web" that was downloaded before stops working"#)
                && r.err.contains(" Type its name to confirm: "),
            "{:?}",
            r.err
        );
        assert_eq!(rotation_sent(&h, c), Some(json!({})), "{cluster}");
    }
}

// A rotation the API refuses is not waited for, and there is no new
// kubeconfig to download.
#[tokio::test]
async fn clusters_rotate_kubeconfig_errors() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", true);
    h.api
        .edit_cluster(c, |c| c["status"] = json!("provisioning"));
    let args = ["clusters", "rotate-kubeconfig", "web", "--yes", "--wait"];
    let r = h
        .run(&args)
        .await
        .fails_with("Cluster is not yet ready. Current status: provisioning (409 not_ready)");
    assert!(
        r.out.is_empty() && !r.err.contains("accepted") && !r.err.contains(DOWNLOAD_HINT),
        "{r:?}"
    );

    // The wait goes on through these, but the request itself is not repeated.
    h.api.edit_cluster(c, |c| c["status"] = json!("running"));
    h.api.fail(
        "POST /api/v1/organizations/*/clusters/*/kubeconfig/rotation",
        503,
    );
    h.run(&args)
        .await
        .fails_with("injected failure (503 injected)");
    assert!(h.api.st().rotations.is_empty(), "asked for it again");
    assert_eq!(
        h.api.query(&format!("/clusters/{c}/kubeconfig/rotation")),
        None,
        "waited for a rotation the API refused"
    );

    h.run(&["clusters", "rotate-kubeconfig", "nope", "--yes"])
        .await
        .fails_with(r#"no cluster named "nope""#);

    // A wait that would give up at once is refused before anything is sent.
    let before = h.api.request_count();
    h.run(&[&args[..], &["--timeout", "0s"]].concat())
        .await
        .fails_with("--timeout must be positive");
    assert_eq!(h.api.request_count(), before);
}

#[tokio::test]
async fn clusters_rotate_kubeconfig_wait() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("web", true);
    let r = h
        .run(&["clusters", "rotate-kubeconfig", "web", "--yes", "--wait"])
        .await
        .ok();
    assert!(
        r.err.starts_with(
            "Rotation of the kubeconfig of web accepted.\n\
             kubeconfig of web: rotating\n\
             kubeconfig of web: done\n"
        ) && r.err.ends_with(": norkeel kubeconfig web -f FILE\n"),
        "{:?}",
        r.err
    );
    assert_eq!(
        squash(&r.out),
        "State: done\nRequested: 2027-01-01T04:00:00Z\n"
    );

    // The API has no time for a rotation that somebody asked for by hand.
    h.api.st().on_rotation_get = Some(Box::new(|r| r["requested_at"] = Value::Null));
    let r = h
        .run(&["clusters", "rotate-kubeconfig", "web", "--yes", "--wait"])
        .await
        .ok();
    assert_eq!(squash(&r.out), "State: done\nRequested:\n");
}

// norkeel kubeconfig gives a private cluster's proxy kubeconfig, which a
// rotation leaves alone: there is nothing to download again.
#[tokio::test]
async fn clusters_rotate_kubeconfig_private_has_no_download_hint() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("db", false);
    // A cluster whose endpoint the API does not name is private.
    let old = h.api.add_cluster("old", false);
    h.api.edit_cluster(old, |c| {
        c.as_object_mut().unwrap().remove("public_endpoint");
    });
    let args = ["clusters", "rotate-kubeconfig", "", "--yes", "--wait"];
    for name in ["db", "old"] {
        for n in [4, 5] {
            let mut args = args[..n].to_vec();
            args[2] = name;
            let r = h.run(&args).await.ok();
            assert!(r.err.contains("accepted"), "{args:?}: {:?}", r.err);
            assert!(!r.err.contains(DOWNLOAD_HINT), "{args:?}: {:?}", r.err);
        }
    }
}

// The API cannot read the state for a moment (it answers 500 when it does not
// reach the management cluster), or a gateway does not reach the API: the
// rotation goes on, and so does the wait.
#[tokio::test]
async fn clusters_rotate_kubeconfig_wait_retries() {
    for code in [500, 502, 503, 504] {
        let h = Harness::new().await.signed_in();
        h.api.add_cluster("web", true);
        h.api.fail(
            "GET /api/v1/organizations/*/clusters/*/kubeconfig/rotation",
            code,
        );
        let r = h
            .run(&["clusters", "rotate-kubeconfig", "web", "--yes", "--wait"])
            .await
            .ok();
        let want = "kubeconfig of web: state unavailable, retrying\n\
                    kubeconfig of web: rotating\n\
                    kubeconfig of web: done\n";
        assert!(r.err.contains(want), "{code}: {:?}", r.err);
        assert!(squash(&r.out).contains("State: done"), "{code}: {r:?}");
    }
}

// Any other answer ends the wait, such as for a cluster that was deleted.
#[tokio::test]
async fn clusters_rotate_kubeconfig_wait_stops_on_other_errors() {
    for code in [403, 404] {
        let h = Harness::new().await.signed_in();
        h.api.add_cluster("web", true);
        h.api.fail(
            "GET /api/v1/organizations/*/clusters/*/kubeconfig/rotation",
            code,
        );
        let r = h
            .run(&["clusters", "rotate-kubeconfig", "web", "--yes", "--wait"])
            .await
            .fails_with(&format!("injected failure ({code} injected)"));
        assert!(
            r.out.is_empty() && !r.err.contains(DOWNLOAD_HINT),
            "{code}: {r:?}"
        );
    }
}

#[tokio::test]
async fn clusters_rotate_kubeconfig_wait_times_out() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("web", true);
    h.api.st().on_rotation_get = Some(Box::new(|r| *r = rotation("rotating")));
    let r = h
        .run(&[
            "clusters",
            "rotate-kubeconfig",
            "web",
            "--yes",
            "--wait",
            "--timeout",
            "500ms",
        ])
        .await
        .fails_with(
            r#"gave up waiting for kubeconfig of web after 500ms (last status "rotating"); the operation goes on in the background"#,
        );
    // The state is printed once, not on every poll, and the old kubeconfig
    // could still be the one to download.
    assert_eq!(
        r.err.matches("kubeconfig of web: rotating").count(),
        1,
        "{:?}",
        r.err
    );
    assert!(r.out.is_empty() && !r.err.contains(DOWNLOAD_HINT), "{r:?}");
}
