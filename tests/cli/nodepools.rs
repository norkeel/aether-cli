//! The cases of the Go CLI's nodepools_test.go.

use serde_json::{Value, json};
use uuid::Uuid;

use crate::fake::*;

fn pool(h: &Harness, c: Uuid, name: &str) -> Value {
    h.api
        .pool(c, name)
        .unwrap_or_else(|| panic!("no pool {name}"))
}

fn pool_put(h: &Harness, c: Uuid, name: &str) -> Option<Value> {
    let id = pool(h, c, name)["id"].as_str().unwrap().to_string();
    h.api.body("PUT", &format!("/clusters/{c}/nodepools/{id}"))
}

fn counts(p: &Value) -> (i64, i64, i64) {
    (
        p["min_nodes"].as_i64().unwrap(),
        p["desired_nodes"].as_i64().unwrap(),
        p["max_nodes"].as_i64().unwrap(),
    )
}

fn typed(p: Value) -> norkeel::models::NodePool {
    serde_json::from_value(p).unwrap()
}

fn create_args<'a>(name: &'a str, more: &[&'a str]) -> Vec<&'a str> {
    let mut v = vec!["nodepools", "create", name, "-c", "web"];
    v.extend(POOL_SIZE_FLAGS);
    v.extend_from_slice(more);
    v
}

#[tokio::test]
async fn node_pools_list_table() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.add_pool(c, "default", 2, 2, 2);
    h.api.add_pool(c, "burst", 1, 3, 5);
    h.api.edit_pool(c, "burst", |p| {
        p["current_nodes"] = json!(0);
        p["suspended_at"] = json!("1970-01-01T00:00:00Z");
    });
    let r = h.run(&["nodepools", "list", "-c", "web"]).await.ok();
    // Columns after the id: NAME SIZE NODES MIN MAX STATUS.
    assert_eq!(
        table_rows(&r.out),
        [
            "default 2 vCPU, 4 GB, 40 GB disk 2/2 2 2 running",
            "burst 2 vCPU, 4 GB, 40 GB disk 0 1 5 running (suspended: unpaid invoice)",
        ]
    );
}

#[tokio::test]
async fn node_pools_get() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    let id = h.api.add_pool(c, "gpu", 1, 1, 3);
    h.api.edit_pool(c, "gpu", |p| {
        p["status_message"] = json!("1 node draining");
        p["node_labels"] = json!({"tier": "web", "accel": "a100"});
        p["node_taints"] = json!([{"key": "dedicated", "value": "gpu", "effect": "NoSchedule"}, {"key": "spot", "effect": "NoExecute"}]);
    });
    for r in ["gpu".to_string(), id.to_string()] {
        let out = h
            .run(&["nodepools", "get", &r, "--cluster", "web"])
            .await
            .ok()
            .out;
        for want in [
            "Name: gpu",
            "Nodes: 1 running (autoscaling, min 1, max 3)",
            "Status message: 1 node draining",
            "Labels: accel=a100, tier=web",
            "Taints: dedicated=gpu:NoSchedule, spot:NoExecute",
        ] {
            assert!(
                squash(&out).contains(want),
                "{r}: stdout missing {want:?}:\n{out}"
            );
        }
    }
    h.run(&["nodepools", "get", "cpu", "-c", "web"])
        .await
        .fails_with("cluster web has no node pool \"cpu\"; see `norkeel nodepools list -c web`");
}

#[tokio::test]
async fn node_pools_create_wait() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    let r = h
        .run(&[
            "nodepools",
            "create",
            "gpu",
            "-c",
            "web",
            "--vcpus",
            "8",
            "--memory",
            "32",
            "--disk",
            "100",
            "--nodes",
            "2",
            "--min-nodes",
            "1",
            "--max-nodes",
            "4",
            "--label",
            "tier=gpu",
            "--label",
            "empty=",
            "--taint",
            "dedicated=gpu:NoSchedule",
            "--wait",
        ])
        .await
        .ok();
    for want in [
        "Node pool gpu accepted on cluster web.",
        "node pool gpu: provisioning, 1 node (min 1, max 4)",
        "node pool gpu: running, 2 nodes (min 1, max 4)",
    ] {
        assert!(r.err.contains(want), "stderr missing {want:?}: {:?}", r.err);
    }
    let out = squash(&r.out);
    assert!(
        out.contains("Status: running")
            && out.contains("Nodes: 2 running (autoscaling, min 1, max 4)"),
        "{:?}",
        r.out
    );
    // The budget is what makes the API autoscale: 1 to 4 nodes of 8 vCPU, 32 GB.
    assert_eq!(
        h.api
            .body("POST", &format!("/clusters/{c}/nodepools"))
            .unwrap(),
        json!({"name": "gpu", "vcpus": 8, "memory_gb": 32, "disk_gb": 100, "min_nodes": 1, "max_nodes": 4, "desired_nodes": 2,
            "min_vcpus": 8, "max_vcpus": 32, "min_memory_gb": 32, "max_memory_gb": 128,
            "node_labels": {"empty": "", "tier": "gpu"}, "node_taints": [{"key": "dedicated", "value": "gpu", "effect": "NoSchedule"}]})
    );
}

#[tokio::test]
async fn node_pools_create_sends_only_given_counts() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.run(&create_args("small", &[])).await.ok();
    assert_eq!(
        h.api
            .body("POST", &format!("/clusters/{c}/nodepools"))
            .unwrap(),
        json!({"name": "small", "vcpus": 2, "memory_gb": 4, "disk_gb": 40})
    );
}

#[tokio::test]
async fn node_pools_create_rejects_bad_input() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    for (more, want) in [
        (
            &["--label", "novalue"][..],
            r#"--label "novalue": want key=value"#,
        ),
        (&["--label", "=v"], r#"--label "=v": want key=value"#),
        (&["--taint", "k=v"], "want key[=value]:Effect"),
        (
            &["--taint", "k=v:NoSchedule", "--taint", "k:Never"],
            "the effect must be",
        ),
    ] {
        h.run(&create_args("p", more)).await.fails_with(want);
    }
    assert!(
        h.api
            .body("POST", &format!("/clusters/{c}/nodepools"))
            .is_none(),
        "a pool was created from bad input"
    );
    h.run(&["nodepools", "create", "p", "-c", "web", "--vcpus", "2"])
        .await
        .fails_with("--memory");
}

// degraded is not terminal: the wait goes on through it, showing why, and
// ends once the pool runs.
#[tokio::test]
async fn node_pools_create_wait_through_degraded() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("web", false);
    let mut reads = 0;
    h.api.st().on_pool_get = Some(Box::new(move |p| {
        reads += 1;
        if reads == 1 {
            p["status"] = json!("degraded");
            p["status_message"] = json!("MachinesNotReady");
        }
    }));
    let r = h
        .run(&[
            "nodepools",
            "create",
            "gpu",
            "-c",
            "web",
            "--vcpus",
            "8",
            "--memory",
            "32",
            "--disk",
            "100",
            "--wait",
        ])
        .await
        .ok();
    assert!(
        r.err
            .contains("node pool gpu: degraded, 0/1 nodes: MachinesNotReady")
            && r.err.contains("node pool gpu: running, 1/1 nodes"),
        "{:?}",
        r.err
    );
}

// A pool being deleted never settles: the wait ends with that.
#[tokio::test]
async fn node_pools_create_wait_stops_when_deleting() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("web", false);
    h.api.st().on_pool_get = Some(Box::new(|p| p["status"] = json!("deleting")));
    h.run(&create_args("db", &["--wait"]))
        .await
        .fails_with("node pool db is being deleted");
}

// An autoscaling pool has settled once it runs at least its minimum.
#[tokio::test]
async fn node_pools_wait_autoscaling_at_minimum() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.add_pool(c, "burst", 1, 1, 3);
    h.api.st().on_pool_get = Some(Box::new(|p| p["desired_nodes"] = json!(2)));
    let r = h
        .run(&[
            "nodepools",
            "scale",
            "burst",
            "-c",
            "web",
            "--max-nodes",
            "2",
            "--wait",
            "--timeout",
            "2s",
        ])
        .await
        .ok();
    assert!(
        r.err
            .contains("node pool burst: running, 1 node (min 1, max 2)"),
        "{:?}",
        r.err
    );
}

#[tokio::test]
async fn node_pools_scale_range_and_wait() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.add_pool(c, "burst", 1, 2, 5);

    // Moving the range sends it as counts and as the budget; the desired
    // count stays where it is when it is inside the new range.
    h.run(&[
        "nodepools",
        "scale",
        "burst",
        "-c",
        "web",
        "--min-nodes",
        "2",
        "--max-nodes",
        "8",
    ])
    .await
    .ok();
    assert_eq!(
        pool_put(&h, c, "burst").unwrap(),
        json!({"min_nodes": 2, "desired_nodes": 2, "max_nodes": 8, "min_vcpus": 4, "max_vcpus": 16, "min_memory_gb": 8, "max_memory_gb": 32})
    );

    let r = h
        .run(&[
            "nodepools",
            "scale",
            "burst",
            "-c",
            "web",
            "--nodes",
            "4",
            "--wait",
        ])
        .await
        .ok();
    assert!(
        r.err
            .contains("node pool burst: scaling, 3 nodes (min 2, max 8)")
            && r.err
                .contains("node pool burst: running, 4 nodes (min 2, max 8)"),
        "{:?}",
        r.err
    );
    assert!(
        r.out.contains("4 running (autoscaling, min 2, max 8)"),
        "{:?}",
        r.out
    );
    assert!(
        r.err.contains(
            "Node pool burst autoscales: the autoscaler sets its node count between 2 and 8"
        ),
        "{:?}",
        r.err
    );
    // A count alone leaves the stored budget as it is.
    assert_eq!(
        pool_put(&h, c, "burst").unwrap(),
        json!({"min_nodes": 2, "desired_nodes": 4, "max_nodes": 8})
    );

    // The API's validation error comes through.
    h.run(&["nodepools", "scale", "burst", "-c", "web", "--nodes", "20"])
        .await
        .fails_with("min_nodes <= desired_nodes <= max_nodes");
}

// Right after an update the API can still read a fixed pool as running on
// the old count: the wait goes on until the counts match.
#[tokio::test]
async fn node_pools_scale_wait_ignores_stale_running() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.add_pool(c, "burst", 2, 2, 2);
    let mut reads = 0;
    h.api.st().on_pool_get = Some(Box::new(move |p| {
        reads += 1;
        if reads == 1 {
            p["status"] = json!("running");
        }
    }));
    let r = h
        .run(&[
            "nodepools",
            "scale",
            "burst",
            "-c",
            "web",
            "--nodes",
            "3",
            "--wait",
        ])
        .await
        .ok();
    assert!(
        r.err
            .contains("node pool burst: running, 2/3 nodes\nnode pool burst: running, 3/3 nodes\n"),
        "{:?}",
        r.err
    );
    assert!(
        r.out.contains("3 running, 3 desired"),
        "the wait ended on the stale read: {:?}",
        r.out
    );
}

// A fixed pool given an explicit range is not forced to stay fixed.
#[tokio::test]
async fn node_pools_scale_fixed_pool_with_range() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.add_pool(c, "default", 2, 2, 2);
    h.run(&[
        "nodepools",
        "scale",
        "default",
        "-c",
        "web",
        "--nodes",
        "3",
        "--max-nodes",
        "6",
    ])
    .await
    .ok();
    assert_eq!(counts(&pool(&h, c, "default")), (2, 3, 6));
    // A count below the fixed one widens the range down to it.
    h.api.add_pool(c, "small", 2, 2, 2);
    h.run(&[
        "nodepools",
        "scale",
        "small",
        "-c",
        "web",
        "--nodes",
        "1",
        "--max-nodes",
        "5",
    ])
    .await
    .ok();
    assert_eq!(counts(&pool(&h, c, "small")), (1, 1, 5));
}

// --nodes alone on a fixed pool without a budget sends no budget: the zeros
// only clear a stored one.
#[tokio::test]
async fn node_pools_scale_fixed_sends_no_budget() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.add_pool(c, "default", 2, 2, 2);
    h.run(&["nodepools", "scale", "default", "-c", "web", "--nodes", "3"])
        .await
        .ok();
    assert_eq!(
        pool_put(&h, c, "default").unwrap(),
        json!({"min_nodes": 3, "desired_nodes": 3, "max_nodes": 3})
    );
}

#[tokio::test]
async fn node_pools_delete() {
    let mut h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.add_pool(c, "default", 1, 1, 1);
    h.run(&["nodepools", "delete", "default", "-c", "web"])
        .await
        .fails_with(r#"refusing to delete node pool "default" without --yes"#);
    assert_eq!(
        pool(&h, c, "default")["status"],
        "running",
        "pool changed without confirmation"
    );

    (h.terminal, h.stdin) = (true, "default\n".into());
    let r = h
        .run(&["nodepools", "delete", "default", "-c", "web", "--wait"])
        .await
        .ok();
    for want in [
        r#"This deletes node pool "default""#,
        "Node pool default is being deleted.",
        "node pool default: deleting\nnode pool default: deleted",
    ] {
        assert!(r.err.contains(want), "stderr missing {want:?}: {:?}", r.err);
    }
    assert!(h.api.pool(c, "default").is_none(), "pool still present");
}

#[tokio::test]
async fn node_pools_delete_with_yes_does_not_wait() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.add_pool(c, "default", 1, 1, 1);
    let r = h
        .run(&["nodepools", "delete", "default", "-c", "web", "-y"])
        .await
        .ok();
    assert!(!r.err.contains("default: deleted"), "{:?}", r.err);
    assert_eq!(pool(&h, c, "default")["status"], "deleting");
}

#[test]
fn parse_labels() {
    let m = norkeel::cli::parse_labels(&["a=1".into(), "b=x=y".into(), "a=2".into()]).unwrap();
    assert_eq!(m.len(), 2);
    assert_eq!((m["a"].as_str(), m["b"].as_str()), ("2", "x=y"));
    assert!(norkeel::cli::parse_labels(&[]).unwrap().is_empty());
}

#[test]
fn parse_taints_stops_at_first_error() {
    let e = norkeel::cli::parse_taints(&["a:NoSchedule".into(), "b:Bad".into(), "c:Worse".into()])
        .unwrap_err();
    assert!(e.to_string().contains(r#""b:Bad""#), "{e}");
    let ts = norkeel::cli::parse_taints(&["a:NoSchedule".into(), "b=1:PreferNoSchedule".into()])
        .unwrap();
    assert_eq!(ts.len(), 2);
    assert_eq!(
        (ts[1].effect.as_str(), ts[1].value.as_deref()),
        ("PreferNoSchedule", Some("1"))
    );
}

// A pool suspended for an unpaid invoice while create --wait runs ends the
// wait at once with the reason, and scale --wait refuses before any update.
#[tokio::test]
async fn node_pools_wait_stops_on_suspension() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.st().on_pool_get = Some(Box::new(|p| {
        p["suspended_at"] = json!("2026-12-01T09:00:00Z")
    }));
    let r = h
        .run(&create_args("gpu", &["--nodes", "2", "--wait"]))
        .await
        .fails_with("node pool gpu is suspended for an unpaid invoice since 2026-12-01T09:00:00Z");
    assert!(
        !r.err.contains("gave up waiting"),
        "the wait ran into its timeout: {:?}",
        r.err
    );

    h.run(&[
        "nodepools",
        "scale",
        "gpu",
        "-c",
        "web",
        "--nodes",
        "3",
        "--wait",
    ])
    .await
    .fails_with("paid in the Bridge");
    assert!(
        pool_put(&h, c, "gpu").is_none(),
        "scale sent an update for a suspended pool"
    );
}

// The CLI's range flags make a pool autoscale through the CPU/memory budget,
// which is all the API reads; a missing bound and the start count default
// as the help says.
#[tokio::test]
async fn node_pools_create_autoscaling() {
    for (name, more, (lo, des, hi), (min_v, max_v, min_m, max_m)) in [
        (
            "range",
            &["--min-nodes", "1", "--max-nodes", "3"][..],
            (1, 1, 3),
            (2, 6, 4, 12),
        ),
        ("max only", &["--max-nodes", "3"], (1, 1, 3), (2, 6, 4, 12)),
        (
            "start above min",
            &["--nodes", "2", "--min-nodes", "1", "--max-nodes", "3"],
            (1, 2, 3),
            (2, 6, 4, 12),
        ),
        (
            "start moves into range",
            &["--min-nodes", "2", "--max-nodes", "3"],
            (2, 2, 3),
            (4, 6, 8, 12),
        ),
        (
            "scale to zero",
            &["--min-nodes", "0", "--max-nodes", "3"],
            (0, 1, 3),
            (0, 6, 0, 12),
        ),
        (
            "equal bounds are fixed",
            &["--min-nodes", "2", "--max-nodes", "2"],
            (2, 2, 2),
            (0, 0, 0, 0),
        ),
    ] {
        let h = Harness::new().await.signed_in();
        let c = h.api.add_cluster("web", false);
        let r = h.run(&create_args("auto", more)).await.ok();
        let req = h
            .api
            .body("POST", &format!("/clusters/{c}/nodepools"))
            .unwrap();
        assert_eq!(counts(&req), (lo, des, hi), "{name}");
        let budget = |k: &str| req[k].as_i64().unwrap_or(0);
        assert_eq!(
            (
                budget("min_vcpus"),
                budget("max_vcpus"),
                budget("min_memory_gb"),
                budget("max_memory_gb")
            ),
            (min_v, max_v, min_m, max_m),
            "{name}"
        );
        let (blo, bhi, auto) = norkeel::cli::pool_bounds(&typed(pool(&h, c, "auto")));
        assert!(
            auto == (lo < hi) && (!auto || (blo, bhi) == (lo, hi)),
            "{name}: bounds {blo}..{bhi} autoscaling {auto}"
        );
        assert_eq!(lo == hi, r.out.contains("(fixed)"), "{name}: {:?}", r.out);
    }
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("web", false);
    h.run(&create_args(
        "auto",
        &["--min-nodes", "3", "--max-nodes", "2"],
    ))
    .await
    .fails_with("the minimum 3 is above the maximum 2");
}

// Scale moves a pool between fixed and autoscaling through the budget: a
// range starts autoscaling, min == max sends explicit zeros so the stored
// budget goes away.
#[tokio::test]
async fn node_pools_scale_fixed_autoscaling_round_trip() {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.add_pool(c, "default", 1, 1, 1);

    h.run(&[
        "nodepools",
        "scale",
        "default",
        "-c",
        "web",
        "--max-nodes",
        "3",
    ])
    .await
    .ok();
    let p = pool(&h, c, "default");
    assert_eq!(norkeel::cli::pool_bounds(&typed(p.clone())), (1, 3, true));
    assert_eq!(p["desired_nodes"], 1);

    let r = h
        .run(&[
            "nodepools",
            "scale",
            "default",
            "-c",
            "web",
            "--min-nodes",
            "2",
            "--max-nodes",
            "2",
        ])
        .await
        .ok();
    let req = pool_put(&h, c, "default").unwrap();
    for k in ["min_vcpus", "max_vcpus", "min_memory_gb", "max_memory_gb"] {
        assert_eq!(req[k], json!(0), "{k}: want an explicit 0 in {req}");
    }
    let p = pool(&h, c, "default");
    assert_eq!(norkeel::cli::pool_bounds(&typed(p.clone())), (2, 2, false));
    assert!(
        p["desired_nodes"] == 2 && r.out.contains("(fixed)"),
        "{:?}",
        r.out
    );

    h.run(&[
        "nodepools",
        "scale",
        "default",
        "-c",
        "web",
        "--min-nodes",
        "3",
    ])
    .await
    .fails_with("the minimum 3 is above the maximum 2");
}

// A pool with a node range but no budget (as the CLI created them before it
// sent one) is fixed: the API runs desired_nodes, and so does the display.
#[test]
fn pool_bounds() {
    let base = json!({"id": Uuid::nil(), "name": "p", "vcpus": 2, "memory_gb": 4, "disk_gb": 40, "min_nodes": 0, "max_nodes": 0,
        "desired_nodes": 0, "current_nodes": 0, "status": "running"});
    let with = |extra: Value| {
        let mut p = base.clone();
        for (k, v) in extra.as_object().unwrap() {
            p[k] = v.clone();
        }
        typed(p)
    };
    for (name, p, want) in [
        (
            "range without budget",
            with(json!({"min_nodes": 1, "desired_nodes": 2, "max_nodes": 3})),
            (2, 2, false),
        ),
        (
            "equal budget",
            with(
                json!({"desired_nodes": 2, "min_vcpus": 4, "max_vcpus": 4, "min_memory_gb": 8, "max_memory_gb": 8}),
            ),
            (2, 2, false),
        ),
        (
            "budget",
            with(
                json!({"desired_nodes": 1, "min_vcpus": 2, "max_vcpus": 6, "min_memory_gb": 4, "max_memory_gb": 12}),
            ),
            (1, 3, true),
        ),
        // Not node multiples: the minimum rounds up, the maximum down, and
        // the tighter dimension wins.
        (
            "uneven budget",
            with(
                json!({"desired_nodes": 2, "min_vcpus": 3, "max_vcpus": 9, "min_memory_gb": 4, "max_memory_gb": 14}),
            ),
            (2, 3, true),
        ),
        (
            "memory-only range",
            with(
                json!({"desired_nodes": 1, "min_vcpus": 2, "max_vcpus": 2, "min_memory_gb": 4, "max_memory_gb": 8}),
            ),
            (1, 1, true),
        ),
        (
            "scale to zero",
            with(
                json!({"desired_nodes": 1, "min_vcpus": 0, "max_vcpus": 6, "min_memory_gb": 0, "max_memory_gb": 12}),
            ),
            (0, 3, true),
        ),
    ] {
        assert_eq!(norkeel::cli::pool_bounds(&p), want, "{name}");
    }
}
