//! Authorized-network lists: parsing what the user typed into the CIDRs the
//! API stores, and the checks that keep a change from opening a cluster's API
//! to every address by accident.
//!
//! The rules match the API: it matches IPv4 clients against IPv4 networks
//! (an IPv4-mapped IPv6 client address is unmapped first) and validates each
//! stored entry with Go's `net.ParseCIDR`.

use std::fmt;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};

/// An IP network: an address and a prefix length. An IPv4-mapped IPv6 address
/// (`::ffff:10.0.0.1`) stays IPv6, as Go's `netip.Prefix` keeps it.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, PartialOrd, Ord)]
pub struct Prefix {
    v6: bool,
    /// The address; an IPv4 one in the low 32 bits.
    addr: u128,
    bits: u8,
}

impl Prefix {
    pub fn new(ip: IpAddr, bits: u8) -> Prefix {
        match ip {
            IpAddr::V4(a) => Prefix {
                v6: false,
                addr: u32::from(a) as u128,
                bits,
            },
            IpAddr::V6(a) => Prefix {
                v6: true,
                addr: u128::from(a),
                bits,
            },
        }
    }

    pub fn bits(&self) -> u8 {
        self.bits
    }

    pub fn bit_len(&self) -> u8 {
        if self.v6 { 128 } else { 32 }
    }

    pub fn is4(&self) -> bool {
        !self.v6
    }

    pub fn addr(&self) -> IpAddr {
        if self.v6 {
            IpAddr::V6(Ipv6Addr::from(self.addr))
        } else {
            IpAddr::V4(Ipv4Addr::from(self.addr as u32))
        }
    }

    /// The host bits of the address, cleared.
    pub fn masked(&self) -> Prefix {
        let host = self.bit_len() - self.bits;
        let mask = if host >= 128 { 0 } else { !0u128 << host };
        let width_mask = if self.v6 { !0u128 } else { u32::MAX as u128 };
        Prefix {
            addr: self.addr & mask & width_mask,
            ..*self
        }
    }

    pub fn is_single_ip(&self) -> bool {
        self.bits == self.bit_len()
    }

    /// Whether `ip` lies in this network; never across address families.
    pub fn contains(&self, other: &Prefix) -> bool {
        self.v6 == other.v6 && {
            let host = self.bit_len() - self.bits;
            host >= 128 || (self.addr ^ other.addr) >> host == 0
        }
    }

    fn is4in6(&self) -> bool {
        self.v6 && self.addr >> 32 == 0xffff
    }

    fn is_unspecified(&self) -> bool {
        self.addr == 0
    }

    /// The two networks one bit longer that make up this masked one.
    pub fn halves(&self) -> (Prefix, Prefix) {
        let lo = Prefix {
            bits: self.bits + 1,
            ..*self
        };
        let hi = Prefix {
            addr: self.addr | 1u128 << (self.bit_len() - self.bits - 1),
            ..lo
        };
        (lo, hi)
    }
}

impl fmt::Display for Prefix {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}/{}", self.addr(), self.bits)
    }
}

/// `0.0.0.0/0`: every IPv4 address.
pub const ALL_IPV4: Prefix = Prefix {
    v6: false,
    addr: 0,
    bits: 0,
};
/// `::/0`: every IPv6 address.
pub const ALL_IPV6: Prefix = Prefix {
    v6: true,
    addr: 0,
    bits: 0,
};
/// `0.0.0.0/8` (RFC 1122 "this network"): no client connects from it.
const THIS_NETWORK: Prefix = Prefix {
    v6: false,
    addr: 0,
    bits: 8,
};
/// `::ffff:0:0/96`, where the IPv4-mapped addresses live.
const IPV4_MAPPED: Prefix = Prefix {
    v6: true,
    addr: 0xffff << 32,
    bits: 96,
};
/// `::/96`, where the deprecated IPv4-compatible addresses (`::a.b.c.d`) live.
const IPV4_COMPATIBLE: Prefix = Prefix {
    v6: true,
    addr: 0,
    bits: 96,
};

/// For each whole family, the networks no client connects from and that allow
/// and set never write: `0.0.0.0/8`; the IPv4-mapped `::ffff:0:0/96`, as the
/// API unmaps client addresses before matching them; and the IPv4-compatible
/// `::/96` (its `::1` alone is accepted, and admits no remote client).
fn no_client(all: Prefix) -> &'static [Prefix] {
    if all.v6 {
        &[IPV4_MAPPED, IPV4_COMPATIBLE]
    } else {
        &[THIS_NETWORK]
    }
}

/// Parses an address as Go's `netip.ParseAddr` does, returning it and its
/// zone ("" for none). Only an IPv6 address may carry a zone, and it may not
/// be empty.
fn parse_addr(s: &str) -> Option<(IpAddr, &str)> {
    if let Some((a, zone)) = s.split_once('%') {
        if zone.is_empty() || !a.contains(':') {
            return None;
        }
        return a.parse::<Ipv6Addr>().ok().map(|ip| (IpAddr::V6(ip), zone));
    }
    s.parse::<IpAddr>().ok().map(|ip| (ip, ""))
}

/// Parses `a.b.c.d/n` or an IPv6 network as Go's `netip.ParsePrefix` does:
/// no zone, and a decimal length without sign or leading zero.
fn parse_prefix_strict(s: &str) -> Option<Prefix> {
    let (a, bits) = s.rsplit_once('/')?;
    let (ip, zone) = parse_addr(a)?;
    if !zone.is_empty() || bits.is_empty() || !bits.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    if bits.len() > 1 && bits.starts_with('0') {
        return None;
    }
    let n: u32 = bits.parse().ok()?;
    let p = Prefix::new(ip, 0);
    (n <= p.bit_len() as u32).then_some(Prefix { bits: n as u8, ..p })
}

/// Parses `s` as a prefix, or a bare address as a single host (/32 or /128),
/// without changing the address family. Surrounding spaces are ignored.
pub fn parse_prefix(s: &str) -> Result<Prefix, String> {
    let s = s.trim();
    if let Some(p) = parse_prefix_strict(s) {
        return Ok(p);
    }
    // A zone holding a slash is a CIDR with a zone, which is no network;
    // any other zone is dropped, as netip.PrefixFrom drops it.
    match parse_addr(s) {
        Some((ip, zone)) if !zone.contains('/') => {
            let p = Prefix::new(ip, 0);
            Ok(Prefix {
                bits: p.bit_len(),
                ..p
            })
        }
        _ => Err(format!("{s:?} is neither a CIDR nor an IP address")),
    }
}

/// Whether the API's validation (Go's `net.ParseCIDR`) refuses the entry `s`.
pub fn api_rejects(s: &str) -> bool {
    let Some((a, n)) = s.split_once('/') else {
        return true;
    };
    let Some((ip, zone)) = parse_addr(a) else {
        return true;
    };
    if !zone.is_empty() || n.is_empty() || n.len() > 7 || !n.bytes().all(|b| b.is_ascii_digit()) {
        return true;
    }
    let bits: u32 = n.parse().unwrap_or(u32::MAX);
    bits > Prefix::new(ip, 0).bit_len() as u32
}

/// Whether `p` is an IPv4 network shorter than /8 or an IPv6 one shorter than
/// /16: one the CLI warns about, and never suggests.
pub fn broad_network(p: &Prefix) -> bool {
    if p.is4() { p.bits < 8 } else { p.bits < 16 }
}

pub fn family(p: &Prefix) -> &'static str {
    if p.is4() { "IPv4" } else { "IPv6" }
}

/// Whether every address of `p` is one no client connects from: a network
/// inside `0.0.0.0/8`, or `::/128`.
fn matches_no_client(p: &Prefix) -> bool {
    if p.is4() {
        p.bits >= THIS_NETWORK.bits && THIS_NETWORK.contains(p)
    } else {
        p.is_unspecified() && p.is_single_ip()
    }
}

/// An IPv4-mapped prefix longer than /96 as the IPv4 network it spells,
/// masked, and whether it was one. Anything else comes back masked.
pub fn unmap_prefix(p: Prefix) -> (Prefix, bool) {
    if p.is4in6() && p.bits > 96 {
        let v4 = Prefix {
            v6: false,
            addr: p.addr & u32::MAX as u128,
            bits: p.bits - 96,
        };
        return (v4.masked(), true);
    }
    (p.masked(), false)
}

/// The error `msg`, ending in a suggestion to give `shown` instead, unless
/// `example` is a network the CLI would itself warn about or refuse.
fn refusal(msg: String, example: Prefix, shown: String) -> String {
    if broad_network(&example) || matches_no_client(&example) {
        return msg;
    }
    format!("{msg}, such as {shown}")
}

/// Turns what the user typed into the canonical masked network to send to
/// the API.
///
/// An IPv4-mapped IPv6 form (`::ffff:10.0.0.1`, `::ffff:10.0.0.0/120`) becomes
/// its IPv4 equivalent: the API unmaps client addresses before matching them,
/// so a mapped entry would match no one and could lock the user out. A mapped
/// prefix of /96 or shorter is refused: it is no IPv4 network, and is most
/// likely an IPv4 prefix length typed after a mapped address.
///
/// Networks that match no client are refused too: the unspecified address
/// (`0.0.0.0`, `::`), any network inside `0.0.0.0/8`, and the deprecated
/// IPv4-compatible form (`::10.0.0.1`), which the API stores as an IPv6
/// address.
pub fn parse_cidr(s: &str) -> Result<String, String> {
    let p = parse_prefix(s)?;
    let typed = s.trim();
    if p.is4in6() && p.bits <= 96 {
        let msg = format!(
            "{typed:?} is an IPv4-mapped address with a /{} prefix, which as IPv6 is the network {}, not an IPv4 network; give the IPv4 network instead",
            p.bits,
            p.masked()
        );
        let v4 = Prefix {
            v6: false,
            addr: p.addr & u32::MAX as u128,
            bits: 32,
        };
        // Suggest the network the IPv4 length names, or the bare address for
        // a longer one.
        if p.bits > 32 {
            return Err(refusal(msg, v4, v4.addr().to_string()));
        }
        let example = Prefix { bits: p.bits, ..v4 }.masked();
        return Err(refusal(msg, example, example.to_string()));
    }
    let (p, _) = unmap_prefix(p);
    let ip_is_loopback = p.v6 && p.addr == 1;
    if p.v6
        && p.bits >= 96
        && IPV4_COMPATIBLE.contains(&p)
        && !(p.is_single_ip() && (p.is_unspecified() || ip_is_loopback))
    {
        // ::10.0.0.1 is the deprecated IPv4-compatible form: the API stores it
        // as the IPv6 address ::a00:1, which no client connects from. :: and
        // ::1 are not IPv4-compatible (RFC 4291 2.5.5.1).
        let what = if p.is_single_ip() {
            "is an IPv4-compatible IPv6 address"
        } else {
            "lies in ::/96, the IPv4-compatible range"
        };
        let msg = format!("{typed:?} {what}, which matches no client; give the IPv4 form instead");
        let example = Prefix {
            v6: false,
            addr: p.addr & u32::MAX as u128,
            bits: p.bits - 96,
        };
        return Err(refusal(msg, example, example.to_string()));
    }
    if p.is_unspecified() && p.is_single_ip() {
        // Someone who typed 0.0.0.0 or :: most likely meant every address.
        let all = Prefix { bits: 0, ..p };
        return Err(format!(
            "{typed:?} is the unspecified address, which matches no client; to admit every {} address give {all} with --allow-any",
            family(&p)
        ));
    }
    if matches_no_client(&p) {
        return Err(format!(
            "{typed:?} lies in 0.0.0.0/8, which no client connects from, so it would admit no one"
        ));
    }
    Ok(p.to_string())
}

/// Parses each entry as a network or a bare address, returning the canonical
/// form the API stores, once each and in the order given (`10.0.0.1/24` and
/// `10.0.0.9/24` are both `10.0.0.0/24`).
pub fn normalize_cidrs(input: &[String]) -> Result<Vec<String>, String> {
    let mut out: Vec<String> = Vec::with_capacity(input.len());
    for s in input {
        let c = parse_cidr(s)?;
        if !out.contains(&c) {
            out.push(c);
        }
    }
    Ok(out)
}

/// The key an entry the API already stores compares by: its masked form, or
/// `s` itself, trimmed, when it does not parse. It does not unmap, unlike
/// [`parse_cidr`]: a stored `::ffff:10.0.0.1/128` matches no client, so it is
/// not the same network as `10.0.0.1/32`, and allow or set of the IPv4 form
/// must still write it.
pub fn canonical_cidr(s: &str) -> String {
    match parse_prefix(s) {
        Ok(p) => p.masked().to_string(),
        Err(_) => s.trim().to_string(),
    }
}

/// The entries of `list` that parse, masked.
pub fn prefixes(list: &[String]) -> Vec<Prefix> {
    list.iter()
        .filter_map(|s| parse_prefix(s).ok())
        .map(|p| p.masked())
        .collect()
}

/// Whether `ps` together hold every address of `t`, which must be masked. It
/// splits `t` in halves only where a longer network lies inside it, so the work
/// grows with the number and length of `ps`, not the address space.
pub fn covers(ps: &[Prefix], t: Prefix) -> bool {
    let mut inside = false;
    for p in ps {
        if p.bits <= t.bits && p.contains(&t) {
            return true;
        }
        if p.bits > t.bits && t.contains(p) {
            inside = true;
        }
    }
    if !inside {
        return false;
    }
    let (lo, hi) = t.halves();
    covers(ps, lo) && covers(ps, hi)
}

/// Whether `next` covers every address of the family `all` that a client
/// connects from, and `cur` does not. The networks [`no_client`] lists need no
/// covering: allow and set refuse them.
pub fn opens_family(cur: &[Prefix], next: &[Prefix], all: Prefix) -> bool {
    let nc = no_client(all);
    let with = |ps: &[Prefix]| ps.iter().chain(nc).copied().collect::<Vec<_>>();
    covers(&with(next), all) && !covers(&with(cur), all)
}

/// How `next` would open the API to every address of a family that `cur` does
/// not already admit: by being empty where `cur` is not, or by holding
/// networks that together cover all of IPv4 or IPv6. It names every family it
/// opens, and is empty when nothing new opens.
pub fn opens_to_all(cur: &[String], next: &[String]) -> String {
    if cur.is_empty() {
        // An empty list already admits every address: next can only narrow it.
        return String::new();
    }
    if next.is_empty() {
        return "leaves no authorized networks, which opens the API to every address".into();
    }
    let (cur_p, next_p) = (prefixes(cur), prefixes(next));
    let mut why = Vec::new();
    for all in [ALL_IPV4, ALL_IPV6] {
        if !opens_family(&cur_p, &next_p, all) {
            continue;
        }
        if next_p.contains(&all) {
            why.push(format!(
                "adds {all}, which opens the API to every {} address",
                family(&all)
            ));
        } else {
            why.push(format!(
                "adds networks that together cover every {} address a client connects from ({all}), which opens the API to all of them",
                family(&all)
            ));
        }
    }
    why.join(", and ")
}

/// The networks `next` holds that `cur` does not, compared as
/// [`canonical_cidr`] compares them. Entries that do not parse are left out.
pub fn added(cur: &[String], next: &[String]) -> Vec<Prefix> {
    next.iter()
        .filter_map(|c| {
            let k = canonical_cidr(c);
            if cur.iter().any(|x| canonical_cidr(x) == k) {
                return None;
            }
            parse_prefix(&k).ok()
        })
        .collect()
}

/// The warning for an added network that [`broad_network`] flags, if any: it
/// admits a large share of the internet, which is rarely meant. A /0 gets no
/// warning: [`opens_to_all`] guards it instead.
pub fn broad_warning(p: &Prefix) -> Option<String> {
    (p.bits > 0 && broad_network(p)).then(|| {
        format!(
            "Warning: {p} admits 1/{} of all {} addresses.",
            1u64 << p.bits,
            family(p)
        )
    })
}

/// The stored list with each entry the API's validation rejects but that still
/// reads as a network, such as a bare `192.0.2.1` or a padded `" 10.0.0.0/8 "`,
/// in its masked form, once each. Writing such an entry back unchanged is
/// refused with 422, so every write carries the repaired form. The second
/// value pairs each rewritten entry with its new form.
pub fn repair_stored(stored: &[String]) -> (Vec<String>, Vec<(String, String)>) {
    let mut out: Vec<String> = Vec::with_capacity(stored.len());
    let mut repaired = Vec::new();
    for s in stored {
        let mut s = s.clone();
        if api_rejects(&s) && parse_prefix(&s).is_ok() {
            let k = canonical_cidr(&s);
            if !out.contains(&k) {
                // An entry whose repaired form the list already holds is
                // merged into it, not rewritten.
                repaired.push((s.clone(), k.clone()));
            }
            s = k;
        }
        if !out.contains(&s) {
            out.push(s);
        }
    }
    (out, repaired)
}

fn canonical_sorted(list: &[String]) -> Vec<String> {
    let mut v: Vec<String> = list.iter().map(|s| canonical_cidr(s)).collect();
    v.sort();
    v
}

/// Whether two lists hold the same networks, in any order and in any form the
/// API may have stored them. Duplicates count: a stored list holding one
/// network twice differs from the de-duplicated list set sends, so set still
/// writes it clean.
pub fn same_cidr_set(a: &[String], b: &[String]) -> bool {
    canonical_sorted(a) == canonical_sorted(b)
}

/// Whether two lists hold the same networks, as [`same_cidr_set`] compares
/// them but with duplicates ignored.
pub fn same_networks(a: &[String], b: &[String]) -> bool {
    let (mut x, mut y) = (canonical_sorted(a), canonical_sorted(b));
    x.dedup();
    y.dedup();
    x == y
}

/// `cur` with the networks of `add` that it lacks appended.
pub fn allow(mut cur: Vec<String>, add: &[String]) -> Vec<String> {
    for c in add {
        if !cur.iter().any(|x| &canonical_cidr(x) == c) {
            cur.push(c.clone());
        }
    }
    cur
}

/// `cur` without the entries `args` name. Entries are taken as stored, not
/// unmapped: removing the mapped spelling of a dead entry must not also take
/// the working IPv4 entry with it, while removing `10.0.0.1` also drops a dead
/// `::ffff:10.0.0.1`. An argument that does not parse names a stored entry
/// that does not either, exactly as `show` lists it.
pub fn remove(cur: Vec<String>, args: &[String]) -> Result<Vec<String>, String> {
    let drop: Vec<String> = args.iter().map(|s| canonical_cidr(s)).collect();
    for (s, k) in args.iter().zip(&drop) {
        if parse_prefix(s).is_err() && !cur.iter().any(|c| &canonical_cidr(c) == k) {
            return Err(format!(
                "{k:?} is neither a CIDR, an IP address nor an entry of the cluster's authorized networks"
            ));
        }
    }
    Ok(cur
        .into_iter()
        .filter(|c| {
            if drop.contains(&canonical_cidr(c)) {
                return false;
            }
            // Unmapped here rather than by parse_cidr, whose refusals
            // (0.0.0.0/8, the unspecified address) are for input, not for
            // stored entries.
            match parse_prefix(c) {
                Ok(p) => {
                    let (u, mapped) = unmap_prefix(p);
                    !(mapped && drop.contains(&u.to_string()))
                }
                Err(_) => true,
            }
        })
        .collect())
}

#[cfg(test)]
mod tests;
