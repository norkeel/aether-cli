//! The cases of the Go CLI's catalog_test.go and errors_test.go.

use serde_json::Value;

use crate::fake::*;

fn saved(h: &Harness) -> norkeel::config::File {
    norkeel::config::load(&h.config_path()).unwrap()
}

#[tokio::test]
async fn orgs_list_marks_default() {
    let mut h = Harness::new().await.signed_in();
    h.api.add_org("globex");
    h.env
        .insert("NORKEEL_ORGANIZATION_ID".into(), "acme".into());
    let r = h.run(&["orgs", "list"]).await.ok();
    let lines: Vec<&str> = r.out.trim().lines().collect();
    assert!(
        lines.len() == 3
            && lines[0].contains("DEFAULT")
            && lines[1].trim().ends_with('*')
            && !lines[2].trim().ends_with('*'),
        "table = {:?}",
        r.out
    );
    let r = h.run(&["orgs", "list", "-o", "yaml"]).await.ok();
    assert!(r.out.contains("slug: globex"), "{:?}", r.out);
}

#[tokio::test]
async fn orgs_use() {
    let h = Harness::new().await.signed_in();
    let other = h.api.add_org("globex");
    let id = other["id"].as_str().unwrap();
    // No saved token: the organization is saved with this endpoint.
    let r = h.run(&["orgs", "use", id]).await.ok();
    assert!(
        r.out.contains("Default organization: GLOBEX (globex)"),
        "{:?}",
        r.out
    );
    let f = saved(&h);
    assert!(
        f.organization_id == id && f.endpoint == h.api.url && f.token.is_empty(),
        "saved {f:?}"
    );
    // Later commands use it without --org: the list marks it as the default
    // (the columns after the id are SLUG NAME PLAN DEFAULT; PLAN is empty).
    let r = h.run(&["orgs", "list"]).await.ok();
    assert_eq!(table_rows(&r.out), ["acme Acme", "globex GLOBEX *"]);
    h.run(&["orgs", "use", "nope"])
        .await
        .fails_with("norkeel orgs list");
}

#[tokio::test]
async fn orgs_use_refuses_other_endpoints_token() {
    let h = Harness::new().await.signed_in();
    let prod = norkeel::config::File {
        endpoint: "https://api.example".into(),
        token: "prod-token".into(),
        organization_id: "prod-org".into(),
    };
    norkeel::config::save(&h.config_path(), &prod).unwrap();
    h.run(&["orgs", "use", "acme"])
        .await
        .fails_with("the saved token is for https://api.example");
    assert_eq!(saved(&h), prod, "settings file changed");
}

#[tokio::test]
async fn org_resolution() {
    let h = Harness::new().await.signed_in();
    h.api.add_cluster("web", false);
    let other = h.api.add_org("globex");

    h.run(&["clusters", "list"])
        .await
        .fails_with("several organizations");
    let r = h.run(&["clusters", "list", "--org", "acme"]).await.ok();
    assert!(r.out.contains("web"), "{:?}", r.out);
    // The fake serves acme's routes only, so globex's id reaches the API and 404s.
    h.run(&["clusters", "list", "--org", "globex"])
        .await
        .fails_with("no such organization");
    h.run(&["clusters", "list", "--org", other["id"].as_str().unwrap()])
        .await
        .fails_with("no such organization");
    h.run(&["clusters", "list", "--org", "initech"])
        .await
        .fails_with(r#"no organization "initech""#);

    h.api.st().orgs.clear();
    h.run(&["clusters", "list"])
        .await
        .fails_with("sees no organization");
}

#[tokio::test]
async fn regions() {
    let h = Harness::new().await.signed_in();
    let r = h.run(&["regions"]).await.ok();
    assert!(
        squash(&r.out).contains("hel1 Helsinki FI yes\nfsn1 Falkenstein DE no"),
        "{:?}",
        r.out
    );
    // Regions are public: no token is needed.
    let r = Harness::new().await.run(&["regions"]).await.ok();
    assert!(r.out.contains("Helsinki"));
}

#[tokio::test]
async fn versions_empty_list() {
    let h = Harness::new().await;
    h.api.st().versions.clear();
    let r = h.run(&["versions", "-o", "json"]).await.ok();
    assert!(
        r.err.contains("No version is offered right now") && r.out.trim() == "[]",
        "{r:?}"
    );
}

#[tokio::test]
async fn lists_follow_every_page() {
    let h = Harness::new().await.signed_in();
    h.api.st().page_limit = 2;
    h.api.add_org("b");
    h.api.add_org("c");
    for n in ["a", "b", "c", "d", "e"] {
        h.api.add_cluster(n, false);
    }
    let r = h
        .run(&["clusters", "list", "--org", "acme", "-o", "json"])
        .await
        .ok();
    let cs: Vec<Value> = serde_json::from_str(&r.out).unwrap();
    assert_eq!(cs.len(), 5);
    let q = h.api.query("/clusters").unwrap_or_default();
    assert!(
        q.contains("limit=100") && q.contains("cursor="),
        "last page query = {q:?}"
    );
    let r = h.run(&["orgs", "list"]).await.ok();
    assert_eq!(
        r.out.matches('\n').count(),
        4,
        "orgs over 2 pages: {:?}",
        r.out
    );
}

#[tokio::test]
async fn list_rejects_bad_cursor() {
    let h = Harness::new().await.signed_in();
    h.api.st().bad_cursor = true;
    h.run(&["orgs", "list"])
        .await
        .fails_with(r#"next_cursor that is not a UUID: "not-a-uuid""#);
}

#[tokio::test]
async fn settings_file_problems_stop_every_command() {
    let h = Harness::new().await.signed_in();
    let path = h.config_path();
    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    norkeel::config::write_private(&path, b"{not json").unwrap();
    h.run(&["regions"]).await.fails_with("is not valid JSON");
    assert_eq!(
        h.api.request_count(),
        0,
        "requests made with a broken settings file"
    );
}

#[cfg(unix)]
#[tokio::test]
async fn settings_file_others_can_read_is_refused() {
    use std::os::unix::fs::PermissionsExt;
    let h = Harness::new().await.signed_in();
    let path = h.config_path();
    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    std::fs::write(&path, "{}").unwrap();
    std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o644)).unwrap();
    h.run(&["regions"])
        .await
        .fails_with(&path.display().to_string());
    assert_eq!(h.api.request_count(), 0);
}

#[tokio::test]
async fn cleartext_endpoint_refused() {
    let mut h = Harness::new().await.signed_in();
    h.env
        .insert("NORKEEL_ENDPOINT".into(), "http://api.example".into());
    h.run(&["regions"]).await.fails_with("cleartext");
    // The public versions endpoint takes the same path through the client.
    h.run(&["versions"]).await.fails_with("cleartext");
}

/// Each command step's failure ends the command with the API's error (or
/// the local one), rather than being dropped.
#[tokio::test]
async fn errors_stop_commands() {
    let org = "/api/v1/organizations/*";
    let cluster = format!("{org}/clusters/*");
    let injected = "injected failure (500 injected)";
    let size = POOL_SIZE_FLAGS;
    let with = |base: &[&'static str], more: &[&'static str]| -> Vec<&'static str> {
        [base, more].concat()
    };
    let cases: Vec<(&str, bool, String, Vec<&str>, &str)> = vec![
        (
            "versions",
            false,
            "GET /api/v1/k8s-versions".into(),
            vec!["versions"],
            injected,
        ),
        (
            "orgs list without token",
            false,
            "".into(),
            vec!["orgs", "list"],
            "not signed in",
        ),
        (
            "orgs use list fails",
            true,
            "GET /api/v1/organizations".into(),
            vec!["orgs", "use", "acme"],
            injected,
        ),
        (
            "org lookup fails",
            true,
            "GET /api/v1/organizations".into(),
            vec!["clusters", "list"],
            injected,
        ),
        (
            "cluster lookup without token",
            false,
            "".into(),
            vec!["clusters", "get", "web"],
            "not signed in",
        ),
        (
            "cluster list fails",
            true,
            format!("GET {org}/clusters"),
            vec!["clusters", "get", "web"],
            injected,
        ),
        (
            "create without token",
            false,
            "".into(),
            vec![
                "clusters",
                "create",
                "x",
                "--region",
                "hel1",
                "--version",
                "1.33",
            ],
            "not signed in",
        ),
        (
            "create fails",
            true,
            format!("POST {org}/clusters"),
            vec![
                "clusters",
                "create",
                "x",
                "--region",
                "hel1",
                "--version",
                "1.33",
            ],
            injected,
        ),
        (
            "create wait read fails",
            true,
            format!("GET {cluster}"),
            vec![
                "clusters",
                "create",
                "x",
                "--region",
                "hel1",
                "--version",
                "1.33",
                "--wait",
            ],
            injected,
        ),
        (
            "delete unknown",
            true,
            "".into(),
            vec!["clusters", "delete", "nope", "--yes"],
            r#"no cluster named "nope""#,
        ),
        (
            "delete fails",
            true,
            format!("DELETE {cluster}"),
            vec!["clusters", "delete", "web", "--yes"],
            injected,
        ),
        (
            "delete wait read fails",
            true,
            format!("GET {cluster}"),
            vec!["clusters", "delete", "web", "--yes", "--wait"],
            injected,
        ),
        (
            "network show fails",
            true,
            format!("GET {cluster}/network"),
            vec!["network", "show", "web"],
            injected,
        ),
        (
            "network read fails",
            true,
            format!("GET {cluster}/network"),
            vec!["network", "allow", "web", "192.0.2.1"],
            injected,
        ),
        (
            "network write fails",
            true,
            format!("PUT {cluster}/network"),
            vec!["network", "allow", "web", "192.0.2.1"],
            injected,
        ),
        (
            "network unknown cluster",
            true,
            "".into(),
            vec!["network", "allow", "nope", "192.0.2.1"],
            r#"no cluster named "nope""#,
        ),
        (
            "network show unknown cluster",
            true,
            "".into(),
            vec!["network", "show", "nope"],
            r#"no cluster named "nope""#,
        ),
        (
            "kubeconfig unknown cluster",
            true,
            "".into(),
            vec!["kubeconfig", "nope"],
            r#"no cluster named "nope""#,
        ),
        (
            "pools list unknown cluster",
            true,
            "".into(),
            vec!["nodepools", "list", "-c", "nope"],
            r#"no cluster named "nope""#,
        ),
        (
            "network remove bad cidr",
            true,
            "".into(),
            vec!["network", "remove", "web", "nope"],
            "neither a CIDR",
        ),
        (
            "pools list fails",
            true,
            format!("GET {cluster}/nodepools"),
            vec!["nodepools", "list", "-c", "web"],
            injected,
        ),
        (
            "pool lookup fails",
            true,
            format!("GET {cluster}/nodepools"),
            vec!["nodepools", "get", "default", "-c", "web"],
            injected,
        ),
        (
            "pool lookup unknown cluster",
            true,
            "".into(),
            vec!["nodepools", "get", "default", "-c", "nope"],
            r#"no cluster named "nope""#,
        ),
        (
            "pool create unknown cluster",
            true,
            "".into(),
            with(&["nodepools", "create", "p", "-c", "nope"], &size),
            r#"no cluster named "nope""#,
        ),
        (
            "pool create fails",
            true,
            format!("POST {cluster}/nodepools"),
            with(&["nodepools", "create", "p", "-c", "web"], &size),
            injected,
        ),
        (
            "pool create wait read fails",
            true,
            format!("GET {cluster}/nodepools/*"),
            with(&["nodepools", "create", "p", "-c", "web", "--wait"], &size),
            injected,
        ),
        (
            "pool scale unknown pool",
            true,
            "".into(),
            vec!["nodepools", "scale", "nope", "-c", "web", "--nodes", "1"],
            r#"no node pool "nope""#,
        ),
        (
            "pool scale wait read fails",
            true,
            format!("GET {cluster}/nodepools/*"),
            vec![
                "nodepools",
                "scale",
                "default",
                "-c",
                "web",
                "--nodes",
                "1",
                "--wait",
            ],
            injected,
        ),
        (
            "pool delete unknown pool",
            true,
            "".into(),
            vec!["nodepools", "delete", "nope", "-c", "web", "-y"],
            r#"no node pool "nope""#,
        ),
        (
            "pool delete fails",
            true,
            format!("DELETE {cluster}/nodepools/*"),
            vec!["nodepools", "delete", "default", "-c", "web", "-y"],
            injected,
        ),
    ];
    for (name, signed_in, fail, args, want) in cases {
        let mut h = Harness::new().await;
        if signed_in {
            h = h.signed_in();
        }
        let c = h.api.add_cluster("web", false);
        h.api.add_pool(c, "default", 2, 2, 2);
        if !fail.is_empty() {
            h.api.fail(&fail, 500);
        }
        let r = h.run(&args).await;
        assert!(
            r.code != 0 && r.err.contains(want),
            "{name}: exit {}, stderr {:?}, want {want:?}",
            r.code,
            r.err
        );
    }
}
