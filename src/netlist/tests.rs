//! The pure cases of the Go CLI's network_test.go and cli_test.go, carried
//! over so the rules stay the same.

use super::*;

fn p(s: &str) -> Prefix {
    parse_prefix(s).unwrap_or_else(|e| panic!("{s}: {e}"))
}

fn ps(list: &[&str]) -> Vec<Prefix> {
    list.iter().map(|s| p(s)).collect()
}

fn strings(list: &[&str]) -> Vec<String> {
    list.iter().map(|s| s.to_string()).collect()
}

fn err_of(s: &str) -> String {
    match parse_cidr(s) {
        Ok(got) => panic!("parse_cidr({s:?}) accepted as {got}"),
        Err(e) => e,
    }
}

#[test]
fn normalize_cidrs_cases() {
    for (input, want) in [
        ("10.1.2.3/8", "10.0.0.0/8"),
        (" 192.0.2.7 ", "192.0.2.7/32"),
        ("2001:db8::5/32", "2001:db8::/32"),
        ("2001:DB8::1", "2001:db8::1/128"),
        ("::1", "::1/128"),
        ("0.0.0.0/0", "0.0.0.0/0"),
    ] {
        assert_eq!(parse_cidr(input).as_deref(), Ok(want), "{input:?}");
    }
    for bad in ["", "10.0.0.0/33", "10.0.0", "host.example", "10.0.0.0/8/8"] {
        assert!(
            err_of(bad).contains("neither a CIDR nor an IP"),
            "{bad:?}: {}",
            err_of(bad)
        );
    }
    // The list keeps the given order, drops entries that reduce to one
    // already in it, and fails whole on a bad entry.
    let got = normalize_cidrs(&strings(&[
        "10.0.0.9/24",
        "192.0.2.7",
        "10.0.0.1/24",
        "192.0.2.7/32",
    ]))
    .unwrap();
    assert_eq!(got, ["10.0.0.0/24", "192.0.2.7/32"]);
    assert!(normalize_cidrs(&strings(&["10.0.0.0/8", "bad", "192.0.2.1"])).is_err());
}

#[test]
fn parse_cidr_unmaps_ipv4_mapped_forms() {
    for (input, want) in [
        ("::ffff:10.0.0.1", "10.0.0.1/32"),
        ("::ffff:10.0.0.1/128", "10.0.0.1/32"),
        ("::ffff:10.0.0.0/120", "10.0.0.0/24"),
        ("2001:db8::1", "2001:db8::1/128"),
    ] {
        assert_eq!(parse_cidr(input).as_deref(), Ok(want), "{input:?}");
    }
    assert_eq!(
        normalize_cidrs(&strings(&["::ffff:10.0.0.1", "10.0.0.1/32"]))
            .unwrap()
            .len(),
        1
    );
}

#[test]
fn short_mapped_prefix_names_the_ipv4_network() {
    for (input, net, example) in [
        ("::ffff:203.0.113.9/8", "::/8", "such as 203.0.0.0/8"),
        ("::ffff:203.0.113.9/24", "::/24", "such as 203.0.113.0/24"),
        ("::ffff:203.0.113.9/31", "::/31", "such as 203.0.113.8/31"),
        ("::ffff:203.0.113.9/32", "::/32", "such as 203.0.113.9/32"),
        ("::ffff:203.0.113.9/33", "::/33", "such as 203.0.113.9"),
        ("::ffff:203.0.113.9/80", "::/80", "such as 203.0.113.9"),
        (
            "::ffff:203.0.113.9/96",
            "::ffff:0.0.0.0/96",
            "such as 203.0.113.9",
        ),
    ] {
        let e = err_of(&format!(" {input} "));
        assert!(
            e.ends_with(example)
                && e.contains(&format!("\"{input}\""))
                && e.contains(&format!("the network {net},")),
            "{input}: {e}"
        );
    }
    assert_eq!(
        parse_cidr("::ffff:203.0.113.9/97").as_deref(),
        Ok("128.0.0.0/1")
    );
}

#[test]
fn short_mapped_prefix_is_refused() {
    for input in [
        "::ffff:203.0.113.0/24",
        "::ffff:0:0/80",
        "::ffff:203.0.113.7/96",
    ] {
        assert!(err_of(input).contains("give the IPv4 network"), "{input}");
    }
}

// A mapped prefix of /0 to /2 is a real IPv6 network: the refusal must not
// say it matches no client, and must never suggest 0.0.0.0/0. Up to /7 it
// suggests no IPv4 network at all, since every one would be broader than /8.
#[test]
fn very_short_mapped_prefix_refusal() {
    for (input, net) in [
        ("::ffff:203.0.113.7/0", "::/0"),
        ("::ffff:203.0.113.7/1", "::/1"),
        ("::ffff:203.0.113.7/2", "::/2"),
        ("::ffff:203.0.113.7/7", "::/7"),
    ] {
        let e = err_of(input);
        assert!(
            e.contains(&format!("the network {net}"))
                && !e.contains("matches no client")
                && !e.contains("0.0.0.0/")
                && !e.contains("such as"),
            "{input}: {e}"
        );
    }
    assert!(err_of("::ffff:203.0.113.9/24").contains("such as 203.0.113.0/24"));
}

#[test]
fn mapped_refusal_never_suggests_this_network() {
    for input in [
        "::ffff:0:0/96",
        "::ffff:0.1.2.3/8",
        "::ffff:0.1.2.3/24",
        "::ffff:0.1.2.3/64",
    ] {
        assert!(
            !err_of(input).contains("such as"),
            "{input}: {}",
            err_of(input)
        );
    }
    assert!(err_of("::ffff:1.2.3.4/24").ends_with("such as 1.2.3.0/24"));
}

#[test]
fn unspecified_host_is_refused() {
    for (input, hint) in [
        ("0.0.0.0", "give 0.0.0.0/0 with --allow-any"),
        ("0.0.0.0/32", "give 0.0.0.0/0 with --allow-any"),
        ("::ffff:0.0.0.0", "give 0.0.0.0/0 with --allow-any"),
        ("::", "give ::/0 with --allow-any"),
        ("::0", "give ::/0 with --allow-any"),
        ("0:0:0:0:0:0:0:0", "give ::/0 with --allow-any"),
        (" ::/128 ", "give ::/0 with --allow-any"),
    ] {
        let e = err_of(input);
        assert!(
            e.contains("unspecified address") && e.contains(hint),
            "{input}: {e}"
        );
    }
    assert_eq!(parse_cidr("0.0.0.0/0").as_deref(), Ok("0.0.0.0/0"));
}

#[test]
fn this_network_input_is_refused() {
    for input in [
        "0.1.2.3",
        "0.255.255.255",
        "0.0.0.0/8",
        "0.0.0.0/9",
        "0.1.0.0/16",
        "::ffff:0.1.2.3",
        "::ffff:0.255.0.0/112",
    ] {
        assert!(
            err_of(input).contains("lies in 0.0.0.0/8"),
            "{input}: {}",
            err_of(input)
        );
    }
    for input in ["0.0.0.0/7", "1.0.0.0", "1.2.3.4"] {
        assert!(parse_cidr(input).is_ok(), "{input}");
    }
}

#[test]
fn ipv4_compatible_is_refused() {
    for (input, hint) in [
        ("::10.0.0.1", "such as 10.0.0.1/32"),
        ("::10.0.0.0/120", "such as 10.0.0.0/24"),
        ("::0.1.2.3", ""),
        // The hint is never broader than /8 nor in 0.0.0.0/8.
        ("::10.0.0.0/100", ""),
        ("::/96", ""),
        ("::0.1.0.0/112", ""),
        ("::203.0.113.0/104", "such as 203.0.0.0/8"),
        ("::203.0.113.77/128", "such as 203.0.113.77/32"),
    ] {
        let e = err_of(input);
        let hint_ok = if hint.is_empty() {
            !e.contains("such as")
        } else {
            e.ends_with(hint)
        };
        assert!(e.contains("IPv4-compatible") && hint_ok, "{input}: {e}");
    }
    assert_eq!(parse_cidr("::1").as_deref(), Ok("::1/128"));
    assert_eq!(parse_cidr("::/95").as_deref(), Ok("::/95"));
    // A single IPv4-compatible address and a range of them are named apart.
    assert!(err_of("::10.0.0.1").contains("is an IPv4-compatible IPv6 address"));
    assert!(err_of("::10.0.0.0/120").contains("lies in ::/96, the IPv4-compatible range"));
}

// A zone holding a slash is a CIDR with a zone: it is refused, not read as a
// single host, and a stored one is not "repaired" into one.
#[test]
fn zoned_cidr_is_no_network() {
    assert!(parse_cidr("2001:db8::%x/32").is_err());
    let (out, repaired) = repair_stored(&strings(&["2001:db8::%x/32"]));
    assert!(repaired.is_empty());
    assert_eq!(out, ["2001:db8::%x/32"]);
}

// Stored entries are compared by their masked form only, never unmapped.
#[test]
fn canonical_cidr_cases() {
    for (input, want) in [
        ("::ffff:10.0.0.1/128", "::ffff:10.0.0.1/128"),
        ("::ffff:10.0.0.9/120", "::ffff:10.0.0.0/120"),
        ("::ffff:0:0/96", "::ffff:0.0.0.0/96"),
        ("10.0.0.9/24", "10.0.0.0/24"),
        ("not a cidr", "not a cidr"),
    ] {
        assert_eq!(canonical_cidr(input), want, "{input:?}");
    }
}

// "No change." compares sorted canonical lists with duplicates kept.
#[test]
fn same_cidr_set_cases() {
    for (a, b, want) in [
        (
            &["10.0.0.0/24", "192.0.2.7/32"][..],
            &["192.0.2.7/32", "10.0.0.9/24"][..],
            true,
        ),
        (&[], &[], true),
        (&["legacy"], &["legacy"], true),
        (&["10.0.0.0/24"], &["10.0.0.0/24", "10.0.0.1/24"], false),
        (
            &["10.0.0.0/24", "10.0.0.0/24"],
            &["10.0.0.0/24", "10.0.0.0/24"],
            true,
        ),
        (&["10.0.0.1/32"], &["::ffff:10.0.0.1/128"], false),
        (&["10.0.0.0/24"], &["10.0.0.0/25"], false),
    ] {
        assert_eq!(same_cidr_set(&strings(a), &strings(b)), want, "{a:?} {b:?}");
        assert_eq!(
            same_cidr_set(&strings(b), &strings(a)),
            want,
            "{b:?} {a:?} (not symmetric)"
        );
    }
}

// broad_network owns the boundaries: IPv4 below /8, IPv6 below /16.
#[test]
fn broad_network_cases() {
    for (input, want) in [
        ("0.0.0.0/0", true),
        ("128.0.0.0/1", true),
        ("254.0.0.0/7", true),
        ("10.0.0.0/8", false),
        ("203.0.113.7/32", false),
        ("::/0", true),
        ("2000::/3", true),
        ("2000::/15", true),
        ("2001::/16", false),
        ("2001:db8::/32", false),
    ] {
        assert_eq!(broad_network(&p(input)), want, "{input}");
    }
}

/// Networks that together cover the masked prefix `t` except the holes. A
/// hole holding all of `t` (equal, shorter or unmasked) leaves nothing to
/// cover, so the split stops there and never halves a /128.
fn cover_except(t: Prefix, holes: &[Prefix]) -> Vec<String> {
    let overlaps = |a: &Prefix, b: &Prefix| {
        let m = a.bits.min(b.bits);
        a.v6 == b.v6
            && Prefix { bits: m, ..*a }.masked().addr == Prefix { bits: m, ..*b }.masked().addr
    };
    if holes.iter().any(|h| h.bits <= t.bits && h.contains(&t)) {
        return Vec::new();
    }
    if !holes.iter().any(|h| overlaps(&t, h)) {
        return vec![t.to_string()];
    }
    let (lo, hi) = t.halves();
    let mut out = cover_except(lo, holes);
    out.extend(cover_except(hi, holes));
    out
}

#[test]
fn opens_to_all_cases() {
    let empty = "leaves no authorized networks, which opens the API to every address";
    let all_v6_opens = "adds networks that together cover every IPv6 address a client connects from (::/0), which opens the API to all of them";
    let v4 = "adds networks that together cover every IPv4 address a client connects from (0.0.0.0/0), which opens the API to all of them";
    let s = |l: &[&str]| strings(l);
    let cases: Vec<(&str, Vec<String>, Vec<String>, String)> = vec![
        ("open stays open", vec![], vec![], "".into()),
        (
            "a /0 on an open cluster narrows it",
            vec![],
            s(&["0.0.0.0/0"]),
            "".into(),
        ),
        ("emptying", s(&["10.0.0.0/8"]), vec![], empty.into()),
        (
            "emptying a stored /0",
            s(&["0.0.0.0/0"]),
            vec![],
            empty.into(),
        ),
        (
            "unchanged",
            s(&["10.0.0.0/8"]),
            s(&["10.0.0.0/8"]),
            "".into(),
        ),
        (
            "adds IPv4 /0",
            s(&["10.0.0.0/8"]),
            s(&["10.0.0.0/8", "0.0.0.0/0"]),
            "adds 0.0.0.0/0, which opens the API to every IPv4 address".into(),
        ),
        (
            "adds IPv6 /0",
            s(&["10.0.0.0/8"]),
            s(&["::/0"]),
            "adds ::/0, which opens the API to every IPv6 address".into(),
        ),
        (
            "stored /0 kept",
            s(&["0.0.0.0/0"]),
            s(&["192.0.2.0/24", "0.0.0.0/0"]),
            "".into(),
        ),
        (
            "stored unmasked /0 kept",
            s(&["10.1.2.3/0"]),
            s(&["0.0.0.0/0"]),
            "".into(),
        ),
        (
            "the other family's /0 is new",
            s(&["0.0.0.0/0"]),
            s(&["0.0.0.0/0", "::/0"]),
            "adds ::/0, which opens the API to every IPv6 address".into(),
        ),
        (
            "unparsable entries are no /0",
            s(&["legacy-entry"]),
            s(&["legacy-entry", "0.0.0.0/0"]),
            "adds 0.0.0.0/0, which opens the API to every IPv4 address".into(),
        ),
        (
            "an unparsable entry alone",
            s(&["10.0.0.0/8"]),
            s(&["legacy-entry"]),
            "".into(),
        ),
        (
            "IPv4 halves",
            s(&["10.0.0.0/8"]),
            s(&["0.0.0.0/1", "128.0.0.0/1"]),
            v4.into(),
        ),
        (
            "both families",
            s(&["10.0.0.0/8"]),
            s(&["::/0", "0.0.0.0/1", "128.0.0.0/1"]),
            format!("{v4}, and adds ::/0, which opens the API to every IPv6 address"),
        ),
        (
            "halves already stored",
            s(&["0.0.0.0/1", "128.0.0.0/1"]),
            s(&["0.0.0.0/1", "128.0.0.0/1", "::/1"]),
            "".into(),
        ),
        (
            "a stored /0 covers the halves",
            s(&["0.0.0.0/0"]),
            s(&["0.0.0.0/1", "128.0.0.0/1"]),
            "".into(),
        ),
        (
            "dropping a half narrows",
            s(&["0.0.0.0/1", "128.0.0.0/1"]),
            s(&["0.0.0.0/1"]),
            "".into(),
        ),
        (
            "all but 0.0.0.0/8 already stored",
            s(&[
                "1.0.0.0/8",
                "2.0.0.0/7",
                "4.0.0.0/6",
                "8.0.0.0/5",
                "16.0.0.0/4",
                "32.0.0.0/3",
                "64.0.0.0/2",
                "128.0.0.0/1",
            ]),
            s(&["0.0.0.0/0"]),
            "".into(),
        ),
        (
            "all IPv6 but the mapped range",
            s(&["10.0.0.0/8"]),
            cover_except(ALL_IPV6, &[IPV4_MAPPED]),
            all_v6_opens.into(),
        ),
        (
            "all IPv6 but one more /96",
            s(&["10.0.0.0/8"]),
            cover_except(ALL_IPV6, &[p("::fffe:0:0/96")]),
            "".into(),
        ),
        (
            "all IPv6 but both no-client /96s",
            s(&["10.0.0.0/8"]),
            cover_except(ALL_IPV6, &[IPV4_COMPATIBLE, IPV4_MAPPED]),
            all_v6_opens.into(),
        ),
        (
            "and a real hole",
            s(&["10.0.0.0/8"]),
            cover_except(
                ALL_IPV6,
                &[IPV4_COMPATIBLE, IPV4_MAPPED, p("2001:db8::/32")],
            ),
            "".into(),
        ),
        (
            "stored padded /0 kept",
            s(&[" 0.0.0.0/0 "]),
            s(&["0.0.0.0/0", "192.0.2.0/24"]),
            "".into(),
        ),
    ];
    for (name, cur, next, want) in cases {
        assert_eq!(opens_to_all(&cur, &next), want, "{name}");
    }
}

#[test]
fn halves_cases() {
    for (input, want) in [
        ("0.0.0.0/0", "0.0.0.0/1 128.0.0.0/1"),
        ("10.0.0.0/8", "10.0.0.0/9 10.128.0.0/9"),
        ("10.0.0.0/31", "10.0.0.0/32 10.0.0.1/32"),
        ("::/0", "::/1 8000::/1"),
        ("2001:db8::/127", "2001:db8::/128 2001:db8::1/128"),
    ] {
        let (lo, hi) = p(input).halves();
        assert_eq!(format!("{lo} {hi}"), want, "{input}");
    }
}

// covers splits down to single addresses, across byte boundaries.
#[test]
fn covers_hosts() {
    let hosts: Vec<Prefix> = (0..=255u8)
        .map(|i| Prefix::new(IpAddr::V4(Ipv4Addr::new(10, 0, 0, i)), 32))
        .collect();
    let net24 = p("10.0.0.0/24");
    assert!(covers(&hosts, net24), "256 hosts do not cover their /24");
    let mut fewer = hosts.clone();
    fewer.remove(77);
    assert!(!covers(&fewer, net24), "255 hosts cover a /24");
    assert!(
        covers(&prefixes(&strings(&["::", "::1"])), p("::/127")),
        "two /128s do not cover their /127"
    );
}

#[test]
fn covers_cases() {
    for (input, want) in [
        (&["0.0.0.0/0"][..], true),
        (&["0.0.0.0/1", "128.0.0.0/1"], true),
        (
            &["0.0.0.0/1", "128.0.0.0/2", "192.0.0.0/3", "224.0.0.0/3"],
            true,
        ),
        (&["0.0.0.0/1", "128.0.0.0/2", "192.0.0.0/3"], false),
        (&["0.0.0.0/1", "::/1", "8000::/1"], false),
        (
            &["0.0.0.0/1", "0.0.0.0/2", "128.0.0.0/1", "128.0.0.0/1"],
            true,
        ),
        (&["10.0.0.0/8"], false),
    ] {
        assert_eq!(covers(&ps(input), ALL_IPV4), want, "{input:?}");
    }
    assert!(covers(&ps(&["::/1", "8000::/1"]), ALL_IPV6));
    assert!(!covers(&ps(&["::/1", "8000::/2"]), ALL_IPV6));
}

// Every sibling prefix on the way down to ::/96 together covers all of IPv6
// that a client connects from, as parse_cidr refuses ::/96 itself.
#[test]
fn ipv6_cover_all_but_ipv4_compatible_needs_allow_any() {
    let next: Vec<String> = (1..=96u8)
        .map(|b| {
            Prefix {
                v6: true,
                addr: 1u128 << (128 - b),
                bits: b,
            }
            .to_string()
        })
        .collect();
    let cur = strings(&["10.0.0.0/8"]);
    assert!(opens_to_all(&cur, &next).contains("every IPv6 address"));
    assert_eq!(opens_to_all(&cur, &next[1..]), "", "without ::/1's sibling");
}

#[test]
fn repair_stored_cases() {
    let pair = |a: &str, b: &str| (a.to_string(), b.to_string());
    for (name, stored, out, repaired) in [
        ("empty", vec![], vec![], vec![]),
        (
            "bare before its /32 merges into it",
            vec!["192.0.2.1", "192.0.2.1/32"],
            vec!["192.0.2.1/32"],
            vec![pair("192.0.2.1", "192.0.2.1/32")],
        ),
        (
            "bare after its /32 is merged, not rewritten",
            vec!["192.0.2.1/32", "192.0.2.1"],
            vec!["192.0.2.1/32"],
            vec![],
        ),
        (
            "padding is masked too",
            vec![" 10.1.2.3/8 "],
            vec!["10.0.0.0/8"],
            vec![pair(" 10.1.2.3/8 ", "10.0.0.0/8")],
        ),
        (
            "an unmasked entry the API accepts stays",
            vec!["10.1.2.3/8", " 10.0.0.0/8 "],
            vec!["10.1.2.3/8", "10.0.0.0/8"],
            vec![pair(" 10.0.0.0/8 ", "10.0.0.0/8")],
        ),
        (
            "a stored mapped address is not unmapped",
            vec!["::ffff:10.0.0.1"],
            vec!["::ffff:10.0.0.1/128"],
            vec![pair("::ffff:10.0.0.1", "::ffff:10.0.0.1/128")],
        ),
        (
            "a zone is dropped",
            vec!["fe80::1%eth0"],
            vec!["fe80::1/128"],
            vec![pair("fe80::1%eth0", "fe80::1/128")],
        ),
        (
            "unrepairable entries stay, once",
            vec!["office-vpn", "office-vpn"],
            vec!["office-vpn"],
            vec![],
        ),
    ] {
        let (got, rep) = repair_stored(&strings(&stored));
        assert_eq!((got, rep), (strings(&out), repaired), "{name}");
    }
}

// The IPv6 cover that skips both no-client /96s is made only of networks
// allow accepts and sends as given, so it is a list a user can actually send.
#[test]
fn ipv6_no_client_cover_is_accepted() {
    for s in cover_except(ALL_IPV6, &[IPV4_COMPATIBLE, IPV4_MAPPED]) {
        assert_eq!(
            parse_cidr(&s).as_deref(),
            Ok(s.as_str()),
            "the cover holds {s}"
        );
    }
}

// A hole that holds all of the prefix to cover, or is unmasked, leaves
// nothing to list rather than splitting down to a /128.
#[test]
fn cover_except_enclosing_hole() {
    for (t, hole, want) in [
        ("2001:db8::/120", "2001:db8::/32", vec![]),
        ("2001:db8::/32", "2001:db8::1/32", vec![]),
        ("2001:db8::/31", "2001:db8::1/32", vec!["2001:db9::/32"]),
    ] {
        assert_eq!(cover_except(p(t), &[p(hole)]), strings(&want), "{t} {hole}");
    }
}

#[test]
fn api_rejects_matches_go_net_parse_cidr() {
    for ok in [
        "10.0.0.0/8",
        "10.0.0.0/08",
        "10.1.2.3/8",
        "::/0",
        "::ffff:10.0.0.1/128",
        "2001:db8::/32",
        "0.0.0.0/0",
    ] {
        assert!(!api_rejects(ok), "{ok}");
    }
    for bad in [
        "192.0.2.1",
        " 10.0.0.0/8 ",
        "office-vpn",
        "10.0.0.0/33",
        "fe80::1%eth0/64",
        "10.0.0.0/+8",
        "",
    ] {
        assert!(api_rejects(bad), "{bad}");
    }
}

#[test]
fn broad_warning_text() {
    assert_eq!(
        broad_warning(&p("2000::/15")).unwrap(),
        "Warning: 2000::/15 admits 1/32768 of all IPv6 addresses."
    );
    assert_eq!(
        broad_warning(&p("128.0.0.0/1")).unwrap(),
        "Warning: 128.0.0.0/1 admits 1/2 of all IPv4 addresses."
    );
    assert!(broad_warning(&p("0.0.0.0/0")).is_none());
    assert!(broad_warning(&p("10.0.0.0/8")).is_none());
}
