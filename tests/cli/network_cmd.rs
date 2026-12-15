//! The network command cases of the Go CLI's network_test.go and cli_test.go.

use uuid::Uuid;

use crate::fake::*;

/// The last body written to the cluster's network.
fn put(h: &Harness, c: Uuid) -> Option<serde_json::Value> {
    h.api.body("PUT", &format!("/clusters/{c}/network"))
}

/// A harness with one cluster "web" storing `cidrs`.
async fn web(cidrs: &[&str]) -> (Harness, Uuid) {
    let h = Harness::new().await.signed_in();
    let c = h.api.add_cluster("web", false);
    h.api.set_cidrs(c, cidrs);
    (h, c)
}

fn args<'a>(base: &[&'a str], more: &[&'a str]) -> Vec<&'a str> {
    let mut v = base.to_vec();
    v.extend_from_slice(more);
    v
}

#[tokio::test]
async fn network_show() {
    let (h, c) = web(&[]).await;
    let r = h.run(&["network", "show", "web"]).await.ok();
    let s = squash(&r.out);
    assert!(
        s.contains("Authorized networks: any address (no restriction)")
            && s.contains("Rate limit: 10 connections/s, burst 20")
            && r.out.contains(&c.to_string()),
        "{:?}",
        r.out
    );
    let r = h.run(&["network", "show", "web", "-o", "json"]).await.ok();
    assert!(
        r.out.contains(r#""authorized_cidrs": []"#) && r.out.contains(r#""burst": 20"#),
        "{:?}",
        r.out
    );
}

#[tokio::test]
async fn network_set() {
    let (h, c) = web(&[]).await;
    let r = h
        .run(&["network", "set", "web", "198.51.100.0/24", "2001:db8::1"])
        .await
        .ok();
    assert!(
        r.out.contains("198.51.100.0/24, 2001:db8::1/128"),
        "{:?}",
        r.out
    );
    assert_eq!(h.api.cidrs(c), ["198.51.100.0/24", "2001:db8::1/128"]);
    assert_eq!(
        h.api.network(c)["api_server_rate_limit"]["max_connections_per_second"],
        10
    );

    h.run(&["network", "set", "web"])
        .await
        .fails_with("give at least one network, or --allow-any");
    h.run(&["network", "set", "web", "300.1.1.1"])
        .await
        .fails_with("neither a CIDR nor an IP");
    assert_eq!(h.api.cidrs(c).len(), 2, "rejected sets changed the list");

    let r = h.run(&["network", "set", "web", "--allow-any"]).await.ok();
    assert!(r.out.contains("any address"), "{:?}", r.out);
    assert!(h.api.cidrs(c).is_empty());
}

#[tokio::test]
async fn network_no_change_skips_write() {
    // Entries the API stored unmasked still match what the user types.
    let (h, c) = web(&["10.1.2.3/8", "legacy-entry"]).await;
    let r = h.run(&["network", "allow", "web", "10.0.0.0/8"]).await.ok();
    assert!(
        r.err.contains("No change.") && r.out.contains("10.1.2.3/8, legacy-entry"),
        "{r:?}"
    );
    assert!(put(&h, c).is_none(), "an unchanged list was written");

    // The API refuses a write that keeps an entry it cannot parse, naming
    // it; removing that entry by its listed text, beside the unmasked one,
    // is what gets the cluster unstuck.
    h.run(&["network", "deny", "web", "10.9.9.9/8"])
        .await
        .fails_with("legacy-entry");
    assert_eq!(h.api.cidrs(c).len(), 2, "a refused write changed the list");
    h.run(&[
        "network",
        "deny",
        "web",
        "10.9.9.9/8",
        "legacy-entry",
        "--allow-any",
    ])
    .await
    .ok();
    assert!(h.api.cidrs(c).is_empty());
}

// Entries that reduce to the same CIDR are sent once by allow and set, and a
// set naming the current list in the same order changes nothing.
#[tokio::test]
async fn network_duplicates() {
    let (h, c) = web(&[]).await;
    h.run(&[
        "network",
        "set",
        "web",
        "10.0.0.1/24",
        "10.0.0.9/24",
        "203.0.113.7",
        "203.0.113.7/32",
    ])
    .await
    .ok();
    assert_eq!(h.api.cidrs(c), ["10.0.0.0/24", "203.0.113.7/32"]);
    h.run(&[
        "network",
        "allow",
        "web",
        "192.0.2.1",
        "192.0.2.1/32",
        " 192.0.2.1 ",
        "10.0.0.5/24",
    ])
    .await
    .ok();
    assert_eq!(
        h.api.cidrs(c),
        ["10.0.0.0/24", "203.0.113.7/32", "192.0.2.1/32"]
    );
    let r = h
        .run(&[
            "network",
            "set",
            "web",
            "10.0.0.3/24",
            "203.0.113.7",
            "192.0.2.1",
            "10.0.0.0/24",
        ])
        .await
        .ok();
    assert!(
        r.err.contains("No change.") && r.out.contains("10.0.0.0/24, 203.0.113.7/32, 192.0.2.1/32"),
        "{r:?}"
    );
    h.run(&[
        "network",
        "remove",
        "web",
        "10.0.0.0/24",
        "10.0.0.200/24",
        "203.0.113.7",
    ])
    .await
    .ok();
    assert_eq!(h.api.cidrs(c), ["192.0.2.1/32"]);
}

// allow and set send what the user typed in a mapped form as the IPv4
// network, and send nothing, nor warn about a broad network, when one entry
// is refused.
#[tokio::test]
async fn network_mapped_input_is_sent_as_ipv4() {
    let (h, c) = web(&[]).await;
    h.run(&[
        "network",
        "set",
        "web",
        "::ffff:10.0.0.0/120",
        "::FFFF:192.0.2.7",
        "2001:db8::1",
    ])
    .await
    .ok();
    assert_eq!(
        h.api.cidrs(c),
        ["10.0.0.0/24", "192.0.2.7/32", "2001:db8::1/128"]
    );
    let before = put(&h, c);
    // The mapped spelling of an entry already there is no change.
    let r = h
        .run(&["network", "allow", "web", "::ffff:10.0.0.77/120"])
        .await
        .ok();
    assert!(r.err.contains("No change."), "{r:?}");
    for a in [
        &[
            "network",
            "allow",
            "web",
            "128.0.0.0/1",
            "::ffff:198.51.100.0/24",
        ][..],
        &["network", "set", "web", "::/1", "::ffff:0:0/96"],
    ] {
        let r = h.run(a).await.fails_with("not an IPv4 network");
        assert!(!r.err.contains("Warning"), "{a:?}: {:?}", r.err);
    }
    assert_eq!(
        put(&h, c),
        before,
        "no change or a refused entry still sent an update"
    );
}

// allow of the mapped spelling adds the working IPv4 entry next to a dead
// stored mapped one, and keeps the dead one.
#[tokio::test]
async fn network_allow_mapped_next_to_stored_mapped() {
    let (h, c) = web(&["::ffff:10.0.0.1/128"]).await;
    h.run(&["network", "allow", "web", "::ffff:10.0.0.1"])
        .await
        .ok();
    assert_eq!(h.api.cidrs(c), ["::ffff:10.0.0.1/128", "10.0.0.1/32"]);
}

// remove takes entries as stored: an IPv4 network also drops a stored mapped
// prefix that unmaps to it, and a dead short mapped prefix that allow would
// refuse can still be removed by its own spelling.
#[tokio::test]
async fn network_remove_mapped_prefixes() {
    let (h, c) = web(&[]).await;
    for (stored, remove, want) in [
        (
            &["::ffff:10.0.0.0/104", "10.0.0.0/8", "192.0.2.0/24"][..],
            &["10.0.0.0/8"][..],
            &["192.0.2.0/24"][..],
        ),
        (
            &["::ffff:10.0.0.0/104", "10.0.0.0/8", "192.0.2.0/24"],
            &["::ffff:10.0.0.0/104"],
            &["10.0.0.0/8", "192.0.2.0/24"],
        ),
        (
            &["::ffff:0:0/96", "192.0.2.0/24"],
            &["::ffff:0.0.0.0/96"],
            &["192.0.2.0/24"],
        ),
        (
            &["::ffff:0:0/96", "192.0.2.0/24"],
            &["0.0.0.0/0"],
            &["::ffff:0:0/96", "192.0.2.0/24"],
        ),
    ] {
        h.api.set_cidrs(c, stored);
        let r = h
            .run(&args(&["network", "remove", "web"], remove))
            .await
            .ok();
        assert_eq!(h.api.cidrs(c), want, "remove {remove:?} from {stored:?}");
        if stored == want {
            assert!(
                r.err.contains("No change."),
                "remove {remove:?} from {stored:?}: {:?}",
                r.err
            );
        }
    }
    // One bad entry fails the whole command: the valid entry before it is
    // not removed either.
    h.api.set_cidrs(c, &["10.0.0.0/8", "192.0.2.0/24"]);
    h.run(&["network", "remove", "web", "10.0.0.0/8", "nope"])
        .await
        .fails_with(r#""nope" is neither a CIDR"#);
    assert_eq!(h.api.cidrs(c), ["10.0.0.0/8", "192.0.2.0/24"]);
}

// allow of a network a stored list already holds twice is no change.
#[tokio::test]
async fn network_allow_over_stored_duplicate_is_no_change() {
    let (h, c) = web(&["10.0.0.0/24", "10.0.0.5/24"]).await;
    let r = h
        .run(&["network", "allow", "web", "10.0.0.0/24"])
        .await
        .ok();
    assert!(r.err.contains("No change."), "{r:?}");
    assert!(put(&h, c).is_none());
}

// The refusal names the cluster and why; emptying keeps its own reason, and
// a /0 already stored needs no flag to stay or to have others removed.
#[tokio::test]
async fn slash_zero_guard_messages() {
    let (h, c) = web(&["10.0.0.0/8"]).await;
    for (a, want) in [
        (
            "allow web 1.2.3.4/0",
            "this change to cluster web adds 0.0.0.0/0, which opens the API to every IPv4 address; pass --allow-any if that is what you want",
        ),
        (
            "set web ::/0",
            "this change to cluster web adds ::/0, which opens the API to every IPv6 address; pass --allow-any if that is what you want",
        ),
        (
            "remove web 10.0.0.0/8",
            "this change to cluster web leaves no authorized networks, which opens the API to every address; pass --allow-any if that is what you want",
        ),
    ] {
        h.run(&args(
            &["network"],
            &a.split_whitespace().collect::<Vec<_>>(),
        ))
        .await
        .fails_with(want);
    }
    assert!(put(&h, c).is_none(), "a refused change was sent");

    // --allow-any on allow lets the /0 through, with no warning.
    let r = h
        .run(&["network", "allow", "web", "0.0.0.0/0", "--allow-any"])
        .await
        .ok();
    assert_eq!(r.err, "");
    // With the /0 stored: the same list is no change, and removing another
    // entry needs no flag.
    let r = h
        .run(&["network", "set", "web", "0.0.0.0/0", "10.0.0.0/8"])
        .await
        .ok();
    assert_eq!(r.err, "No change.\n");
    h.run(&["network", "remove", "web", "10.0.0.0/8"])
        .await
        .ok();
    assert_eq!(h.api.cidrs(c), ["0.0.0.0/0"]);
}

// The IPv6 warning gives the share of the IPv6 space at the boundary.
#[tokio::test]
async fn broad_ipv6_warning_text() {
    let (h, _) = web(&[]).await;
    let r = h
        .run(&["network", "set", "web", "2001:db8::/15", "::/1"])
        .await
        .ok();
    assert_eq!(
        r.err,
        "Warning: 2000::/15 admits 1/32768 of all IPv6 addresses.\nWarning: ::/1 admits 1/2 of all IPv6 addresses.\n"
    );
}

// The warning names a broad network once, in its canonical form, on stderr
// only, and only for allow and set.
#[tokio::test]
async fn broad_ipv4_warning_text() {
    let (h, _) = web(&[]).await;
    let r = h
        .run(&[
            "network",
            "set",
            "web",
            "1.2.3.4/7",
            "0.0.0.0/7",
            "-o",
            "json",
        ])
        .await
        .ok();
    assert_eq!(
        r.err,
        "Warning: 0.0.0.0/7 admits 1/128 of all IPv4 addresses.\n"
    );
    assert!(
        !r.out.contains("Warning") && r.out.trim().starts_with('{'),
        "{:?}",
        r.out
    );
    let r = h
        .run(&["network", "allow", "web", "200.1.2.3/6"])
        .await
        .ok();
    assert_eq!(
        r.err,
        "Warning: 200.0.0.0/6 admits 1/64 of all IPv4 addresses.\n"
    );
    let r = h
        .run(&[
            "network",
            "remove",
            "web",
            "0.0.0.0/7",
            "200.0.0.0/6",
            "--allow-any",
        ])
        .await
        .ok();
    assert!(!r.err.contains("Warning"), "{:?}", r.err);
}

// A repaired entry is no addition: a broad one is not warned about, and the
// Note goes to stderr after the write, leaving JSON on stdout clean.
#[tokio::test]
async fn repair_note_and_warnings() {
    let (h, c) = web(&[" 128.0.0.0/1 ", "10.0.0.0/8"]).await;
    let r = h
        .run(&["network", "allow", "web", "192.0.2.0/24", "-o", "json"])
        .await
        .ok();
    assert!(
        !r.err.contains("Warning")
            && r.err
                .contains(r#"rewrote the stored entry " 128.0.0.0/1 " as 128.0.0.0/1"#),
        "{:?}",
        r.err
    );
    assert!(
        !r.out.contains("rewrote") && r.out.trim().starts_with('{'),
        "{:?}",
        r.out
    );
    assert_eq!(
        h.api.cidrs(c),
        ["128.0.0.0/1", "10.0.0.0/8", "192.0.2.0/24"]
    );
}

// A failed write rewrote nothing, so it notes nothing; a write that keeps an
// unrepairable entry is refused by the API, also without a Note.
#[tokio::test]
async fn repair_note_only_after_a_write() {
    let (h, c) = web(&["192.0.2.1", "10.0.0.0/8"]).await;
    h.api
        .fail("PUT /api/v1/organizations/*/clusters/*/network", 500);
    let r = h.run(&["network", "allow", "web", "203.0.113.0/24"]).await;
    assert!(
        r.code != 0 && !r.err.contains("rewrote"),
        "failed write: {r:?}"
    );
    h.api.set_cidrs(c, &["192.0.2.1", "office-vpn"]);
    let r = h
        .run(&["network", "allow", "web", "203.0.113.0/24"])
        .await
        .fails_with("office-vpn");
    assert!(!r.err.contains("rewrote"), "{:?}", r.err);
    // The refused write still carried the repaired form.
    let sent = put(&h, c).unwrap().to_string();
    assert!(
        sent.contains(r#""192.0.2.1/32""#) && !sent.contains(r#""192.0.2.1""#),
        "sent {sent}"
    );
    assert_eq!(
        h.api.cidrs(c),
        ["192.0.2.1", "office-vpn"],
        "a refused write changed the list"
    );
}

#[tokio::test]
async fn network_allow_remove_keeps_rate_limit() {
    let (h, c) = web(&[]).await;
    h.run(&["network", "allow", "web", "203.0.113.7", "10.0.0.1/8"])
        .await
        .ok();
    assert_eq!(h.api.cidrs(c), ["203.0.113.7/32", "10.0.0.0/8"]);
    assert_eq!(
        h.api.network(c)["api_server_rate_limit"]["burst"],
        20,
        "rate limit lost"
    );
    h.run(&["network", "remove", "web", "10.0.0.0/8"])
        .await
        .ok();
    // Removing the last entry would open the API to everyone.
    h.run(&["network", "remove", "web", "203.0.113.7/32"])
        .await
        .fails_with("--allow-any");
    assert_eq!(
        h.api.cidrs(c).len(),
        1,
        "last entry was removed without --allow-any"
    );
    h.run(&["network", "allow", "web", "not-an-ip"])
        .await
        .fails_with("neither a CIDR");
}

#[tokio::test]
async fn network_set_same_entries_is_no_change() {
    let (h, c) = web(&["10.0.0.1/24", "203.0.113.7/32"]).await;
    let r = h
        .run(&["network", "set", "web", "203.0.113.7", "10.0.0.0/24"])
        .await
        .ok();
    assert!(r.err.contains("No change."), "{r:?}");
    assert!(
        put(&h, c).is_none(),
        "an unchanged allowlist was sent to the API"
    );
    // Broad networks already stored are not warned about again.
    h.api
        .set_cidrs(c, &["128.0.0.0/1", "10.0.0.0/8", "2000::/3"]);
    let r = h
        .run(&[
            "network",
            "set",
            "web",
            "2000::/3",
            "10.0.0.0/8",
            "128.1.2.3/1",
        ])
        .await
        .ok();
    assert_eq!(r.err, "No change.\n");
    // A set that writes, adding only a narrow network, still warns about
    // none of the broad ones it keeps.
    let r = h
        .run(&[
            "network",
            "set",
            "web",
            "2000::/3",
            "10.0.0.0/8",
            "128.0.0.0/1",
            "192.0.2.0/24",
        ])
        .await
        .ok();
    assert_eq!(r.err, "");
    assert_eq!(h.api.cidrs(c).len(), 4);
    // A stored list holding one network twice is not the list set sends:
    // set writes it once.
    h.api.set_cidrs(c, &["10.0.0.0/24", "10.0.0.1/24"]);
    let r = h.run(&["network", "set", "web", "10.0.0.0/24"]).await.ok();
    assert!(!r.err.contains("No change."), "{r:?}");
    assert_eq!(h.api.cidrs(c), ["10.0.0.0/24"]);
}

// A stored IPv4-mapped entry matches no client, so it is not the IPv4 network
// it spells: set and allow of the IPv4 form must still write, and remove of
// either spelling drops it.
#[tokio::test]
async fn stored_mapped_entry_is_not_its_ipv4_form() {
    for a in [
        &["network", "set", "web", "10.0.0.1"],
        &["network", "allow", "web", "10.0.0.1"],
    ] {
        let (h, c) = web(&["::ffff:10.0.0.1/128"]).await;
        let r = h.run(a).await.ok();
        assert!(!r.err.contains("No change."), "{a:?}: {r:?}");
        assert!(h.api.cidrs(c).contains(&"10.0.0.1/32".to_string()), "{a:?}");
    }
    // Removing the IPv4 spelling drops the dead mapped entry too; removing
    // the mapped spelling drops only that entry, never the working one.
    for (spelling, want) in [
        ("10.0.0.1", &["192.0.2.0/24"][..]),
        ("::ffff:10.0.0.1", &["10.0.0.1/32", "192.0.2.0/24"]),
        ("::ffff:10.0.0.1/128", &["10.0.0.1/32", "192.0.2.0/24"]),
    ] {
        let (h, c) = web(&["::ffff:10.0.0.1/128", "10.0.0.1/32", "192.0.2.0/24"]).await;
        h.run(&["network", "remove", "web", spelling]).await.ok();
        assert_eq!(h.api.cidrs(c), want, "remove {spelling}");
    }
}

#[tokio::test]
async fn short_mapped_prefix_is_refused_by_allow() {
    let (h, c) = web(&[]).await;
    h.run(&["network", "allow", "web", "::ffff:203.0.113.7/96"])
        .await
        .fails_with("give the IPv4 network");
    assert!(h.api.cidrs(c).is_empty());
}

#[tokio::test]
async fn broad_ipv4_network_warns() {
    let (h, c) = web(&[]).await;
    let r = h
        .run(&[
            "network",
            "allow",
            "web",
            "::ffff:203.0.113.7/97",
            "10.0.0.0/8",
        ])
        .await
        .ok();
    assert!(
        r.err
            .contains("Warning: 128.0.0.0/1 admits 1/2 of all IPv4 addresses.")
            && !r.err.contains("10.0.0.0/8 admits"),
        "{:?}",
        r.err
    );
    assert!(h.api.cidrs(c).contains(&"128.0.0.0/1".to_string()));
    let r = h
        .run(&["network", "set", "web", "0.0.0.0/0", "--allow-any"])
        .await
        .ok();
    assert!(!r.err.contains("Warning:"), "{:?}", r.err);
    assert_eq!(h.api.cidrs(c), ["0.0.0.0/0"]);
}

// 0.0.0.0/0 and ::/0 open the API to a whole address family, like an empty
// list, so allow and set refuse them without --allow-any and send nothing.
#[tokio::test]
async fn slash_zero_needs_allow_any() {
    for a in [
        &["network", "allow", "web", "0.0.0.0/0"][..],
        &["network", "allow", "web", "192.0.2.0/24", "::/0"],
        &["network", "set", "web", "10.0.0.0/8", "0.0.0.0/0"],
    ] {
        let (h, c) = web(&["10.0.0.0/8"]).await;
        let r = h.run(a).await.fails_with("--allow-any");
        assert!(!r.err.contains("Warning:"), "{a:?}: {:?}", r.err);
        assert!(put(&h, c).is_none(), "{a:?} sent a change");
    }
    let (h, c) = web(&["10.0.0.0/8"]).await;
    h.run(&["network", "allow", "web", "::/0", "--allow-any"])
        .await
        .ok();
    assert_eq!(h.api.cidrs(c), ["10.0.0.0/8", "::/0"]);
    // A /0 already stored opens nothing new, so keeping it needs no flag.
    h.run(&["network", "set", "web", "::/0", "192.0.2.0/24"])
        .await
        .ok();
    // An empty list already admits every address, so a /0 only narrows it.
    let (h, c) = web(&[]).await;
    h.run(&["network", "allow", "web", "0.0.0.0/0"]).await.ok();
    assert_eq!(h.api.cidrs(c), ["0.0.0.0/0"]);
}

#[tokio::test]
async fn broad_ipv6_network_warns() {
    let (h, _) = web(&[]).await;
    let r = h
        .run(&[
            "network",
            "allow",
            "web",
            "2000::/3",
            "2001:db8::/16",
            "2001:db8::/32",
        ])
        .await
        .ok();
    assert!(
        r.err
            .contains("Warning: 2000::/3 admits 1/8 of all IPv6 addresses.")
            && !r.err.contains("/16 admits")
            && !r.err.contains("/32 admits"),
        "{:?}",
        r.err
    );
}

// An entry the API stored that does not parse can be removed by the name show
// lists; an unparsable argument that names no entry is still an error.
#[tokio::test]
async fn remove_unparsable_stored_entry() {
    let (h, c) = web(&["10.0.0.0/8", "office-vpn", "192.0.2.0/24"]).await;
    h.run(&["network", "remove", "web", "office-vpn", "192.0.2.0/24"])
        .await
        .ok();
    assert_eq!(h.api.cidrs(c), ["10.0.0.0/8"]);
    let before = put(&h, c);
    h.run(&["network", "remove", "web", "not-there"])
        .await
        .fails_with(r#""not-there" is neither a CIDR, an IP address nor an entry"#);
    assert_eq!(put(&h, c), before, "a refused remove sent a change");

    // Mixed with arguments that parse, a missing entry still fails the whole
    // command. Stored entries compare trimmed, and every copy goes.
    h.api
        .set_cidrs(c, &["10.0.0.0/8", " office-vpn ", "legacy", "legacy"]);
    h.run(&[
        "network",
        "remove",
        "web",
        "office-vpn",
        "missing",
        "10.0.0.0/8",
    ])
    .await
    .fails_with(r#""missing" is neither a CIDR"#);
    assert_eq!(put(&h, c), before, "a refused mixed remove sent a change");
    h.run(&["network", "remove", "web", "office-vpn", "legacy"])
        .await
        .ok();
    assert_eq!(h.api.cidrs(c), ["10.0.0.0/8"]);
}

// remove of an IPv4 network in 0.0.0.0/8, which allow refuses, still drops a
// stored mapped entry that unmaps to it, as for any other network.
#[tokio::test]
async fn remove_this_network_drops_stored_mapped() {
    let (h, c) = web(&[]).await;
    for (stored, remove) in [
        (
            &["::ffff:0.0.0.0", "0.0.0.0/32", "192.0.2.0/24"][..],
            "0.0.0.0",
        ),
        (
            &["::ffff:0.1.2.0/120", "0.1.2.0/24", "192.0.2.0/24"],
            "0.1.2.0/24",
        ),
    ] {
        h.api.set_cidrs(c, stored);
        h.run(&["network", "remove", "web", remove]).await.ok();
        assert_eq!(
            h.api.cidrs(c),
            ["192.0.2.0/24"],
            "remove {remove} from {stored:?}"
        );
    }
}

// The broad-network warning comes only once the cluster is found and the /0
// guard has passed, and only for networks the change adds.
#[tokio::test]
async fn broad_warning_only_for_accepted_additions() {
    let (h, c) = web(&[]).await;
    let r = h.run(&["network", "allow", "nosuch", "128.0.0.0/1"]).await;
    assert!(r.code != 0 && !r.err.contains("Warning:"), "{r:?}");
    h.api.set_cidrs(c, &["10.0.0.0/8"]);
    let r = h
        .run(&["network", "allow", "web", "128.0.0.0/1", "0.0.0.0/0"])
        .await;
    assert!(r.code != 0 && !r.err.contains("Warning:"), "{r:?}");
    let r = h
        .run(&["network", "allow", "web", "128.0.0.0/1"])
        .await
        .ok();
    assert!(r.err.contains("Warning: 128.0.0.0/1"), "{:?}", r.err);
    let r = h
        .run(&["network", "allow", "web", "192.0.2.0/24"])
        .await
        .ok();
    assert!(
        !r.err.contains("Warning:"),
        "an entry already stored warned again: {:?}",
        r.err
    );
}

// Networks that together cover a whole family open the API as a /0 does, so
// they need --allow-any too; a cluster already covered needs no flag.
#[tokio::test]
async fn covering_halves_need_allow_any() {
    for a in [
        &["network", "allow", "web", "0.0.0.0/1", "128.0.0.0/1"][..],
        &["network", "allow", "web", "::/1", "8000::/1"],
        &[
            "network",
            "set",
            "web",
            "0.0.0.0/2",
            "64.0.0.0/2",
            "128.0.0.0/1",
        ],
    ] {
        let (h, c) = web(&["10.0.0.0/8"]).await;
        let r = h.run(a).await.fails_with("together cover every");
        assert!(!r.err.contains("Warning:"), "{a:?}: {:?}", r.err);
        assert!(put(&h, c).is_none(), "{a:?} sent a change");
        h.run(&args(a, &["--allow-any"])).await.ok();
    }
    // One half short of the whole family is only warned about.
    let (h, _) = web(&["10.0.0.0/8"]).await;
    h.run(&["network", "allow", "web", "0.0.0.0/1", "128.0.0.0/2"])
        .await
        .ok();
    // Already covered: adding a further half opens nothing new.
    h.run(&["network", "allow", "web", "192.0.0.0/2", "--allow-any"])
        .await
        .ok();
    h.run(&["network", "allow", "web", "203.0.113.0/24"])
        .await
        .ok();
}

// A set that covers every IPv4 address but 0.0.0.0/8, which allow refuses as
// matching no client, opens the API as 0.0.0.0/0 does.
#[tokio::test]
async fn cover_all_but_this_network_needs_allow_any() {
    let (h, _) = web(&["10.0.0.0/8"]).await;
    let a = [
        "network",
        "set",
        "web",
        "1.0.0.0/8",
        "2.0.0.0/7",
        "4.0.0.0/6",
        "8.0.0.0/5",
        "16.0.0.0/4",
        "32.0.0.0/3",
        "64.0.0.0/2",
        "128.0.0.0/1",
    ];
    h.run(&a).await.fails_with("together cover every IPv4");
    h.run(&args(&a, &["--allow-any"])).await.ok();
}

// A change that opens both families names both; --allow-any for one family
// still warns about broad networks of the other.
#[tokio::test]
async fn opens_both_families_and_warns_other_family() {
    let (h, _) = web(&["10.0.0.0/8"]).await;
    let r = h
        .run(&["network", "set", "web", "0.0.0.0/0", "::/0"])
        .await
        .fails_with("every IPv4 address");
    assert!(r.err.contains("every IPv6 address"), "{:?}", r.err);
    let r = h
        .run(&[
            "network",
            "set",
            "web",
            "0.0.0.0/1",
            "128.0.0.0/1",
            "2000::/3",
            "--allow-any",
        ])
        .await
        .ok();
    assert!(
        r.err.contains("Warning: 2000::/3")
            && !r.err.contains("Warning: 0.0.0.0/1")
            && !r.err.contains("Warning: 128.0.0.0/1"),
        "{:?}",
        r.err
    );
}

// Stored entries the API's validation rejects (a bare address, padding) are
// written back in masked form: set repairs them even when the networks are
// the same, and allow and remove carry the repaired form.
#[tokio::test]
async fn legacy_stored_entries_are_repaired() {
    let bare = r#"rewrote the stored entry "192.0.2.1" as 192.0.2.1/32"#;
    let padded = r#"rewrote the stored entry " 10.0.0.0/8 " as 10.0.0.0/8"#;
    for (a, want, notes) in [
        (
            &["network", "set", "web", "192.0.2.1", "10.0.0.0/8"][..],
            &["192.0.2.1/32", "10.0.0.0/8"][..],
            &[bare, padded][..],
        ),
        (
            &["network", "allow", "web", "203.0.113.0/24"],
            &["192.0.2.1/32", "10.0.0.0/8", "203.0.113.0/24"],
            &[bare, padded],
        ),
        (
            &["network", "allow", "web", "192.0.2.1"],
            &["192.0.2.1/32", "10.0.0.0/8"],
            &[bare, padded],
        ),
        // A removed entry is not noted as rewritten.
        (
            &["network", "remove", "web", "192.0.2.1"],
            &["10.0.0.0/8"],
            &[padded],
        ),
        (
            &["network", "remove", "web", "10.0.0.0/8"],
            &["192.0.2.1/32"],
            &[bare],
        ),
    ] {
        let (h, c) = web(&["192.0.2.1", " 10.0.0.0/8 "]).await;
        let r = h.run(a).await.ok();
        assert!(!r.err.contains("No change."), "{a:?}: {:?}", r.err);
        assert_eq!(h.api.cidrs(c), want, "{a:?}");
        assert!(
            r.err.matches("rewrote").count() == notes.len()
                && notes.iter().all(|n| r.err.contains(n)),
            "{a:?}: {:?}",
            r.err
        );
    }
    // A list the API accepts as stored is still no change.
    let (h, _) = web(&["10.0.0.1/8"]).await;
    let r = h.run(&["network", "set", "web", "10.0.0.0/8"]).await.ok();
    assert!(r.err.contains("No change."), "{:?}", r.err);
}

// A list that also keeps an entry no repair fixes is refused by the API on
// any write, so an edit that changes no network sends nothing, as before.
#[tokio::test]
async fn no_repair_only_write_with_unrepairable_entry() {
    for a in [
        &["network", "allow", "web", "192.0.2.1"],
        &["network", "remove", "web", "203.0.113.0/24"],
    ] {
        let (h, c) = web(&["192.0.2.1", "office-vpn", "192.0.2.1"]).await;
        let r = h.run(a).await.ok();
        assert!(r.err.contains("No change."), "{a:?}: {:?}", r.err);
        assert!(put(&h, c).is_none(), "{a:?} sent a change");
    }
}
