//! The cases of the Go CLI's auth_test.go.

use serde_json::Value;

use crate::fake::*;

fn saved(h: &Harness) -> norkeel::config::File {
    norkeel::config::load(&h.config_path()).unwrap()
}

async fn login(h: &mut Harness, extra: &[&str]) -> Run {
    h.stdin = format!("{TEST_TOKEN}\n");
    let mut a = vec!["auth", "login", "--with-token"];
    a.extend_from_slice(extra);
    h.run(&a).await
}

#[tokio::test]
async fn auth_login_prompts_on_terminal() {
    let mut h = Harness::new().await;
    h.terminal = true;
    let r = h.run(&["auth", "login"]).await.ok();
    assert!(r.err.contains("API token (from the Bridge"), "{:?}", r.err);
    assert_eq!(
        saved(&h).token,
        TEST_TOKEN,
        "token not saved from the prompt"
    );

    h.secret = Some(std::sync::Arc::new(|| Err("tty gone".into())));
    h.run(&["auth", "login"]).await.fails_with("tty gone");
}

#[tokio::test]
async fn auth_login_token_input_errors() {
    for (stdin, want) in [
        ("", "no token on standard input"),
        ("   \n", "the token is empty"),
        ("\t \r\n", "the token is empty"),
    ] {
        let mut h = Harness::new().await;
        h.stdin = stdin.into();
        h.run(&["auth", "login", "--with-token"])
            .await
            .fails_with(want);
        assert_eq!(
            h.api.request_count(),
            0,
            "stdin {stdin:?}: requests made with no token"
        );
    }
    // A token without a trailing newline is still read.
    let mut h = Harness::new().await;
    h.stdin = TEST_TOKEN.into();
    h.run(&["auth", "login", "--with-token"]).await.ok();
}

#[tokio::test]
async fn auth_login_several_orgs() {
    let mut h = Harness::new().await;
    let other = h.api.add_org("globex");
    let r = login(&mut h, &[]).await.ok();
    assert!(
        r.out.contains("sees 2 organization(s)") && r.out.contains("norkeel orgs use <slug>"),
        "{:?}",
        r.out
    );
    let f = saved(&h);
    assert!(
        f.organization_id.is_empty() && f.endpoint == h.api.url,
        "saved {f:?}, want no organization and the endpoint"
    );

    h.run(&["orgs", "use", "globex"]).await.ok();
    // Signing in again on the same endpoint keeps the chosen organization.
    let r = login(&mut h, &[]).await.ok();
    assert!(!r.out.contains("Pick one"), "{:?}", r.out);
    assert_eq!(saved(&h).organization_id, other["id"].as_str().unwrap());

    login(&mut h, &["--org", "acme"]).await.ok();
    assert_eq!(saved(&h).organization_id, h.api.org_id().to_string());
    login(&mut h, &["--org", "nope"])
        .await
        .fails_with(r#"no organization "nope""#);
}

#[tokio::test]
async fn auth_login_notes_env_token() {
    let mut h = Harness::new().await.signed_in();
    let r = login(&mut h, &[]).await.ok();
    assert!(
        r.err
            .contains("NORKEEL_API_TOKEN is set and takes precedence"),
        "{:?}",
        r.err
    );
}

#[tokio::test]
async fn auth_logout() {
    let mut h = Harness::new().await;
    let r = h.run(&["auth", "logout"]).await.ok();
    assert!(r.out.contains("No token is saved."), "{:?}", r.out);

    login(&mut h, &[]).await.ok();
    // From another endpoint the saved token is left alone.
    let saved_for = h.api.url.clone();
    h.env
        .insert("NORKEEL_ENDPOINT".into(), "https://api.example".into());
    let r = h.run(&["auth", "logout"]).await.ok();
    assert!(
        r.out
            .contains(&format!("the saved token is for {saved_for}"))
            && !saved(&h).token.is_empty(),
        "{:?}",
        r.out
    );

    h.env.insert("NORKEEL_ENDPOINT".into(), saved_for.clone());
    let r = h.run(&["auth", "logout"]).await.ok();
    assert!(
        r.out.contains("Removed the saved token") && r.out.contains("still valid"),
        "{:?}",
        r.out
    );
    let f = saved(&h);
    assert!(
        f.token.is_empty()
            && f.endpoint == saved_for
            && f.organization_id == h.api.org_id().to_string(),
        "after logout saved {f:?}"
    );
    h.run(&["clusters", "list"])
        .await
        .fails_with("not signed in");
}

#[tokio::test]
async fn auth_status_without_token() {
    let mut h = Harness::new().await;
    let r = h.run(&["auth", "status"]).await;
    assert!(
        r.code != 0
            && r.err == "Error: not signed in\n"
            && r.out.contains("none (run `norkeel auth login`)")
            && r.out.contains(&h.env["NORKEEL_CONFIG"]),
        "{r:?}"
    );
    assert_eq!(
        h.api.request_count(),
        0,
        "status without a token made requests"
    );

    login(&mut h, &[]).await.ok();
    h.env
        .insert("NORKEEL_ENDPOINT".into(), "https://api.example".into());
    let r = h.run(&["auth", "status"]).await.fails_with(&format!(
        "Error: not signed in to https://api.example (the saved token is for {}",
        h.api.url
    ));
    assert!(
        r.out.contains(&format!(
            "none for this endpoint (the saved token is for {}",
            h.api.url
        )),
        "{:?}",
        r.out
    );
}

#[tokio::test]
async fn auth_status_from_settings_file() {
    let mut h = Harness::new().await;
    login(&mut h, &[]).await.ok();
    let r = h.run(&["auth", "status"]).await.ok();
    assert!(
        r.out
            .contains(&format!("{MASKED_TEST_TOKEN} from the settings file"))
            && !r.out.contains(TEST_TOKEN),
        "{:?}",
        r.out
    );
}

#[tokio::test]
async fn auth_status_errors() {
    let mut h = Harness::new().await.signed_in();
    h.api.add_org("globex");
    // The organization cannot be picked: the status is still printed, with
    // no organization line since none was asked for.
    let r = h
        .run(&["auth", "status"])
        .await
        .fails_with("several organizations");
    assert!(
        r.out.contains("Endpoint:") && r.out.contains("Token:") && !r.out.contains("Organization:"),
        "{:?}",
        r.out
    );
    // An organization id the API does not know, from the environment: the
    // status names it as it does one given with --org.
    let missing = uuid::Uuid::new_v4().to_string();
    h.env
        .insert("NORKEEL_ORGANIZATION_ID".into(), missing.clone());
    let r = h
        .run(&["auth", "status"])
        .await
        .fails_with("no such organization");
    assert!(
        squash(&r.out).contains(&format!(
            "Organization: {missing} (could not be read: see the error)"
        )),
        "{:?}",
        r.out
    );
}

// When the organization lookup fails, auth status still shows the endpoint,
// the masked token and the organization asked for, then the lookup's error;
// JSON leaves the organization out rather than printing a partial one.
#[tokio::test]
async fn auth_status_when_the_org_lookup_fails() {
    let missing = uuid::Uuid::new_v4().to_string();
    for (name, org, want_err, forbidden) in [
        (
            "unknown id",
            missing.as_str(),
            "no such organization",
            false,
        ),
        (
            "unknown slug",
            "initech",
            r#"no organization "initech""#,
            false,
        ),
        ("forbidden", "", "role does not allow this", true),
    ] {
        let h = Harness::new().await.signed_in();
        let org = if org.is_empty() {
            h.api.org_id().to_string()
        } else {
            org.to_string()
        };
        for format in ["table", "json"] {
            if forbidden {
                h.api.fail("GET /api/v1/organizations/*", 403); // one-shot
            }
            let r = h
                .run(&["auth", "status", "--org", &org, "-o", format])
                .await
                .fails_with(want_err);
            assert!(!r.out.contains(TEST_TOKEN), "{name}");
            if format == "json" {
                let st: Value = serde_json::from_str(&r.out).unwrap();
                assert!(
                    st["token"] == MASKED_TEST_TOKEN
                        && st["endpoint"] == h.api.url.as_str()
                        && st.get("organization").is_none(),
                    "{name}: {st}"
                );
                continue;
            }
            let got = squash(&r.out);
            for want in [
                format!("Endpoint: {}", h.api.url),
                format!("Token: {MASKED_TEST_TOKEN} from "),
                format!("Organization: {org} (could not be read: see the error)"),
            ] {
                assert!(
                    got.contains(&want),
                    "{name}: stdout missing {want:?}:\n{}",
                    r.out
                );
            }
        }
    }
}
