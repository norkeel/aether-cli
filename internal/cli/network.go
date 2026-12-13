package cli

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/norkeel/aether-cli/internal/client"
)

func (a *app) networkCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "network",
		Short: "Show and change who may reach a cluster's API (authorized networks)",
		Long: `A cluster's authorized networks are the source addresses (CIDRs) allowed
to reach its Kubernetes API, on the public endpoint and through the Norkeel
API. An empty list accepts every address; credentials still apply. A
change takes effect within about half a minute.

A bare address is taken as a single host (/32 or /128). The API matches
IPv4 clients against IPv4 networks, so allow and set read an IPv4-mapped
IPv6 form (::ffff:10.0.0.1, ::ffff:10.0.0.0/120) as the IPv4 network it
spells (10.0.0.1/32, 10.0.0.0/24), and refuse a mapped prefix of /96 or
shorter. remove takes an entry as  show  lists it: removing 10.0.0.1 also
drops a stored ::ffff:10.0.0.1, while removing ::ffff:10.0.0.1 drops only
that entry; an entry stored in a form that is no CIDR is removed by its text,
ignoring surrounding spaces. A stored entry the API now refuses but that reads
as a network (a bare address, surrounding spaces) is rewritten in CIDR form by
any allow, remove or set that writes the list. 0.0.0.0, :: and any network inside 0.0.0.0/8 are
refused by allow and set: they match no client. So is an IPv4-compatible
address (::10.0.0.1): give the IPv4 form.

Without --allow-any, allow and set refuse a change that opens the API to
every IPv4 or IPv6 address the cluster does not already admit: adding
0.0.0.0/0 or ::/0, or networks that together cover a whole family
(0.0.0.0/1 and 128.0.0.0/1). They warn about any other IPv4 network shorter
than /8 or IPv6 network shorter than /16.`,
	}
	cmd.AddCommand(a.networkShowCmd(), a.networkAllowCmd(), a.networkRemoveCmd(), a.networkSetCmd())
	return cmd
}

// normalizeCIDRs parses each entry as a prefix or a bare address, returning
// the canonical prefix form the API stores, once each and in the order given
// (10.0.0.1/24 and 10.0.0.9/24 are both 10.0.0.0/24).
func normalizeCIDRs(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, s := range in {
		c, err := parseCIDR(s)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out, nil
}

// added returns the networks next holds that cur does not, compared as
// canonicalCIDR compares them. Entries that do not parse are left out.
func added(cur, next []string) []netip.Prefix {
	var out []netip.Prefix
	for _, c := range next {
		k := canonicalCIDR(c)
		if slices.ContainsFunc(cur, func(x string) bool { return canonicalCIDR(x) == k }) {
			continue
		}
		if p, err := parsePrefix(k); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// warnBroad warns about each network the change adds that broadNetwork flags:
// it admits a large share of the internet, which is rarely meant
// (::ffff:203.0.113.7/97 reads as 128.0.0.0/1). A /0 gets no warning:
// opensToAll guards it instead.
func (a *app) warnBroad(add []netip.Prefix) {
	for _, p := range add {
		if p.Bits() > 0 && broadNetwork(p) {
			fmt.Fprintf(a.errOut, "Warning: %s admits 1/%d of all %s addresses.\n", p, 1<<p.Bits(), family(p))
		}
	}
}

// opensToAll says how next would open the API to every address of a family
// that cur does not already admit: by being empty where cur is not, or by
// holding networks that together cover all of IPv4 or IPv6 (a /0, or halves
// such as 0.0.0.0/1 and 128.0.0.0/1). It names every family it opens, and
// returns "" when nothing new opens. updateNetwork refuses such a change
// without --allow-any.
func opensToAll(cur, next []string) string {
	if len(cur) == 0 {
		// An empty list already admits every address: next can only narrow it.
		return ""
	}
	if len(next) == 0 {
		return "leaves no authorized networks, which opens the API to every address"
	}
	curP, nextP := prefixes(cur), prefixes(next)
	var why []string
	for _, all := range []netip.Prefix{allIPv4, allIPv6} {
		if !opensFamily(curP, nextP, all) {
			continue
		}
		if slices.Contains(nextP, all) {
			why = append(why, fmt.Sprintf("adds %s, which opens the API to every %s address", all, family(all)))
			continue
		}
		why = append(why, fmt.Sprintf("adds networks that together cover every %s address a client connects from (%s), which opens the API to all of them", family(all), all))
	}
	return strings.Join(why, ", and ")
}

// opensFamily reports whether nextP covers every address of the family all
// that a client connects from, and curP does not. The networks noClient lists
// need no covering: allow and set refuse them, so a list that holds the rest
// of a family (1.0.0.0/8 up to 128.0.0.0/1) already admits all its clients.
func opensFamily(curP, nextP []netip.Prefix, all netip.Prefix) bool {
	nc := noClient[all]
	return covers(slices.Concat(nextP, nc), all) && !covers(slices.Concat(curP, nc), all)
}

var (
	allIPv4 = netip.MustParsePrefix("0.0.0.0/0")
	allIPv6 = netip.MustParsePrefix("::/0")
)

// noClient holds, for each whole family, the networks no client connects
// from and that allow and set never write: 0.0.0.0/8; the IPv4-mapped
// ::ffff:0:0/96, as the API unmaps client addresses before matching them; and
// the IPv4-compatible ::/96 (its ::1 alone is accepted, and admits no remote
// client).
var noClient = map[netip.Prefix][]netip.Prefix{
	allIPv4: {thisNetwork},
	allIPv6: {ipv4Mapped, ipv4Compatible},
}

// repairStored returns the stored list with each entry the API's own
// validation (net.ParseCIDR) rejects but that still reads as a network, such
// as a bare "192.0.2.1" or a padded " 10.0.0.0/8 ", in its masked form, once
// each. Writing such an entry back unchanged is refused with 422, so every
// write carries the repaired form. repaired pairs each rewritten entry with
// its new form.
func repairStored(stored []string) (out []string, repaired [][2]string) {
	out = make([]string, 0, len(stored))
	for _, s := range stored {
		if apiRejects(s) {
			if _, err := parsePrefix(s); err == nil {
				k := canonicalCIDR(s)
				if !slices.Contains(out, k) {
					// An entry whose repaired form the list already holds is
					// merged into it, not rewritten.
					repaired = append(repaired, [2]string{s, k})
				}
				s = k
			}
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, repaired
}

// apiRejects reports whether the API's validation (net.ParseCIDR) refuses
// the entry s.
func apiRejects(s string) bool {
	_, _, err := net.ParseCIDR(s)
	return err != nil
}

// prefixes parses the entries of list that parse, masked.
func prefixes(list []string) []netip.Prefix {
	var out []netip.Prefix
	for _, s := range list {
		if p, err := parsePrefix(s); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

// covers reports whether ps together hold every address of t, which must be
// masked. It splits t in halves only where a longer prefix lies inside it, so
// the work grows with len(ps) and the prefix lengths, not the address space.
func covers(ps []netip.Prefix, t netip.Prefix) bool {
	inside := false
	for _, p := range ps {
		// Contains is false across address families.
		switch {
		case p.Bits() <= t.Bits() && p.Contains(t.Addr()):
			return true
		case p.Bits() > t.Bits() && t.Contains(p.Addr()):
			inside = true
		}
	}
	if !inside {
		return false
	}
	lo, hi := halves(t)
	return covers(ps, lo) && covers(ps, hi)
}

// halves splits the masked prefix t into its two prefixes one bit longer.
func halves(t netip.Prefix) (netip.Prefix, netip.Prefix) {
	b := t.Bits()
	a := t.Addr().AsSlice()
	a[b/8] |= 0x80 >> (b % 8)
	hi, _ := netip.AddrFromSlice(a)
	return netip.PrefixFrom(t.Addr(), b+1), netip.PrefixFrom(hi, b+1)
}

// broadNetwork reports whether p is an IPv4 network shorter than /8 or an
// IPv6 one shorter than /16: one the CLI warns about, and never suggests.
func broadNetwork(p netip.Prefix) bool {
	if p.Addr().Is4() {
		return p.Bits() < 8
	}
	return p.Bits() < 16
}

func family(p netip.Prefix) string {
	if p.Addr().Is4() {
		return "IPv4"
	}
	return "IPv6"
}

// parsePrefix parses s as a prefix, or a bare address as a single host (/32
// or /128), without changing the address family.
func parsePrefix(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if p, err := netip.ParsePrefix(s); err == nil {
		return p, nil
	}
	// ParseAddr reads everything after % as an IPv6 zone, so "2001:db8::%x/32"
	// would come back as the single host 2001:db8::/128: a zone holding a slash
	// is a CIDR with a zone, which is no network.
	ip, err := netip.ParseAddr(s)
	if err != nil || strings.Contains(ip.Zone(), "/") {
		return netip.Prefix{}, fmt.Errorf("%q is neither a CIDR nor an IP address", s)
	}
	return netip.PrefixFrom(ip, ip.BitLen()), nil
}

// parseCIDR turns what the user typed into the canonical masked prefix to
// send to the API.
//
// An IPv4-mapped IPv6 form (::ffff:10.0.0.1, ::ffff:10.0.0.0/120) becomes
// its IPv4 equivalent: the API unmaps client addresses before matching them
// (aether-api internal/k8sproxy/clientip.go), so a mapped entry would match
// no one and could lock the user out. A mapped prefix of /96 or shorter is
// refused: it is no IPv4 network (as IPv6, /2 and shorter even admit real
// IPv6 clients), and is most likely an IPv4 prefix length typed after a mapped
// address.
//
// Networks that match no client are refused too: the unspecified address
// (0.0.0.0, ::), any network inside 0.0.0.0/8, and the deprecated
// IPv4-compatible form (::10.0.0.1), which the API stores as an IPv6 address.
func parseCIDR(s string) (string, error) {
	p, err := parsePrefix(s)
	if err != nil {
		return "", err
	}
	if ip := p.Addr(); ip.Is4In6() {
		if p.Bits() <= 96 {
			msg := fmt.Sprintf("%q is an IPv4-mapped address with a /%d prefix, which as IPv6 is the network %s, not an IPv4 network; give the IPv4 network instead", strings.TrimSpace(s), p.Bits(), p.Masked())
			// Suggest the network the IPv4 length names, or the bare address
			// for a longer one.
			if p.Bits() > 32 {
				example := netip.PrefixFrom(ip.Unmap(), 32)
				return "", refusal(msg, example, example.Addr())
			}
			example := netip.PrefixFrom(ip.Unmap(), p.Bits()).Masked()
			return "", refusal(msg, example, example)
		}
	}
	p, _ = unmapPrefix(p)
	if ip := p.Addr(); ip.Is6() && p.Bits() >= 96 && ipv4Compatible.Contains(ip) && !(p.IsSingleIP() && (ip.IsUnspecified() || ip.IsLoopback())) {
		// ::10.0.0.1 is the deprecated IPv4-compatible form: the API stores
		// it as the IPv6 address ::a00:1, which no client connects from.
		// :: and ::1 are not IPv4-compatible (RFC 4291 2.5.5.1).
		what := "is an IPv4-compatible IPv6 address"
		if !p.IsSingleIP() {
			what = "lies in ::/96, the IPv4-compatible range"
		}
		msg := fmt.Sprintf("%q %s, which matches no client; give the IPv4 form instead", strings.TrimSpace(s), what)
		b := ip.As16()
		example := netip.PrefixFrom(netip.AddrFrom4([4]byte(b[12:])), p.Bits()-96)
		return "", refusal(msg, example, example)
	}
	switch {
	case p.Addr().IsUnspecified() && p.IsSingleIP():
		// Someone who typed 0.0.0.0 or :: most likely meant every address.
		return "", fmt.Errorf("%q is the unspecified address, which matches no client; to admit every %s address give %s with --allow-any", strings.TrimSpace(s), family(p), netip.PrefixFrom(p.Addr(), 0))
	case matchesNoClient(p):
		return "", fmt.Errorf("%q lies in 0.0.0.0/8, which no client connects from, so it would admit no one", strings.TrimSpace(s))
	}
	return p.String(), nil
}

// unmapPrefix turns an IPv4-mapped prefix longer than /96 into the IPv4
// network it spells, masked, and reports whether it did. Anything else comes
// back masked and unchanged.
func unmapPrefix(p netip.Prefix) (netip.Prefix, bool) {
	if ip := p.Addr(); ip.Is4In6() && p.Bits() > 96 {
		return netip.PrefixFrom(ip.Unmap(), p.Bits()-96).Masked(), true
	}
	return p.Masked(), false
}

// refusal is the error msg, ending in a suggestion to give shown (example,
// or its address) instead, unless example is a network the CLI would itself
// warn about or refuse.
func refusal(msg string, example netip.Prefix, shown fmt.Stringer) error {
	if broadNetwork(example) || matchesNoClient(example) {
		return errors.New(msg)
	}
	return fmt.Errorf("%s, such as %s", msg, shown)
}

// thisNetwork is 0.0.0.0/8 (RFC 1122 "this network"): no client connects from
// it.
var thisNetwork = netip.MustParsePrefix("0.0.0.0/8")

// ipv4Mapped is ::ffff:0:0/96, where the IPv4-mapped addresses live.
var ipv4Mapped = netip.MustParsePrefix("::ffff:0:0/96")

// ipv4Compatible is ::/96, where the deprecated IPv4-compatible addresses
// (::a.b.c.d) live.
var ipv4Compatible = netip.MustParsePrefix("::/96")

// matchesNoClient reports whether every address of p is one no client
// connects from: a network inside 0.0.0.0/8, or ::/128.
func matchesNoClient(p netip.Prefix) bool {
	if p.Addr().Is4() {
		return p.Bits() >= thisNetwork.Bits() && thisNetwork.Contains(p.Addr())
	}
	return p.Addr().IsUnspecified() && p.IsSingleIP()
}

// canonicalCIDR is the key an entry the API already stores compares by: its
// masked form, or s itself, trimmed, when it does not parse. It does not unmap, unlike
// parseCIDR: a stored ::ffff:10.0.0.1/128 matches no client, so it is not the
// same network as 10.0.0.1/32, and allow or set of the IPv4 form must still
// write it.
func canonicalCIDR(s string) string {
	if p, err := parsePrefix(s); err == nil {
		return p.Masked().String()
	}
	return strings.TrimSpace(s)
}

// sameCIDRSet reports whether two allowlists hold the same networks, in any
// order and in any form the API may have stored them. Duplicates count: a
// stored list holding one network twice differs from the de-duplicated list
// set sends, so set still writes it clean.
func sameCIDRSet(a, b []string) bool {
	norm := func(in []string) []string {
		out := make([]string, len(in))
		for i, s := range in {
			out[i] = canonicalCIDR(s)
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(norm(a), norm(b))
}

// sameNetworks reports whether two allowlists hold the same networks, as
// sameCIDRSet compares them but with duplicates ignored.
func sameNetworks(a, b []string) bool {
	norm := func(in []string) []string {
		out := make([]string, len(in))
		for i, s := range in {
			out[i] = canonicalCIDR(s)
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	return slices.Equal(norm(a), norm(b))
}

func (a *app) printNetwork(n client.ClusterNetwork) error {
	return a.printObject(n, func() [][2]string { return networkFields(n) })
}

func networkFields(n client.ClusterNetwork) [][2]string {
	allowed := "any address (no restriction)"
	if len(n.AuthorizedCidrs) > 0 {
		allowed = strings.Join(n.AuthorizedCidrs, ", ")
	}
	pairs := [][2]string{{"Cluster", n.ClusterId.String()}, {"Authorized networks", allowed}}
	if rl := n.ApiServerRateLimit; rl != nil {
		pairs = append(pairs, [2]string{"Rate limit", fmt.Sprintf("%d connections/s, burst %d", rl.MaxConnectionsPerSecond, rl.Burst)})
	}
	return pairs
}

// updateNetwork reads the cluster's network settings, lets edit change the
// CIDR list, and writes the result back with the rate limit untouched.
func (a *app) updateNetwork(cmd *cobra.Command, ref string, allowAny bool, edit func([]string) ([]string, error)) error {
	ctx := cmd.Context()
	t, err := a.resolveCluster(ctx, ref)
	if err != nil {
		return err
	}
	c, org, cl := t.c, t.org, t.cluster
	r, err := c.GetClusterNetworkWithResponse(ctx, org, cl.Id)
	if err := check(r, err, 200); err != nil {
		return err
	}
	cur := r.JSON200
	work, repaired := repairStored(cur.AuthorizedCidrs)
	next, err := edit(work)
	if err != nil {
		return err
	}
	add := added(cur.AuthorizedCidrs, next)
	why := opensToAll(cur.AuthorizedCidrs, next)
	if why != "" && !allowAny {
		return fmt.Errorf("this change to cluster %s %s; pass --allow-any if that is what you want", cl.Name, why)
	}
	// A list holding an entry to repair is written even when it means the
	// same networks: the repair is the change.
	same := len(repaired) == 0 && sameCIDRSet(next, cur.AuthorizedCidrs)
	if !same && slices.ContainsFunc(next, apiRejects) {
		// next keeps a stored entry the API refuses and no repair fixes, so
		// any write fails: one that would only repair or de-duplicate the
		// list must not turn a no-op into that failure.
		same = sameNetworks(next, cur.AuthorizedCidrs)
	}
	if same {
		fmt.Fprintln(a.errOut, "No change.")
		return a.printNetwork(*cur)
	}
	if why != "" {
		// Opening a whole family was confirmed with --allow-any: warning
		// about that family's parts would only repeat it. Networks of a
		// family the change does not open are still warned about.
		curP, nextP := prefixes(cur.AuthorizedCidrs), prefixes(next)
		add = slices.DeleteFunc(add, func(p netip.Prefix) bool {
			all := allIPv4
			if p.Addr().Is6() {
				all = allIPv6
			}
			return opensFamily(curP, nextP, all)
		})
	}
	a.warnBroad(add)
	u, err := c.UpsertClusterNetworkWithResponse(ctx, org, cl.Id, client.UpsertClusterNetworkRequest{
		AuthorizedCidrs:    next,
		ApiServerRateLimit: cur.ApiServerRateLimit,
	})
	if err := check(u, err, 200); err != nil {
		return err
	}
	// Noted once the write succeeded: a refused write rewrote nothing.
	for _, rp := range repaired {
		if slices.Contains(next, rp[1]) {
			fmt.Fprintf(a.errOut, "Note: rewrote the stored entry %q as %s, the form the API accepts.\n", rp[0], rp[1])
		}
	}
	return a.printNetwork(*u.JSON200)
}

func (a *app) networkShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <cluster>",
		Short: "Show a cluster's authorized networks",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			t, err := a.resolveCluster(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			r, err := t.c.GetClusterNetworkWithResponse(cmd.Context(), t.org, t.cluster.Id)
			if err := check(r, err, 200); err != nil {
				return err
			}
			return a.printNetwork(*r.JSON200)
		},
	}
}

func (a *app) networkAllowCmd() *cobra.Command {
	var allowAny bool
	cmd := &cobra.Command{
		Use:   "allow <cluster> <cidr>...",
		Short: "Add networks to a cluster's authorized networks",
		Long: `Add networks to a cluster's authorized networks. On a cluster that
accepts every address today, this restricts it to the networks given.`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			add, err := normalizeCIDRs(args[1:])
			if err != nil {
				return err
			}
			return a.updateNetwork(cmd, args[0], allowAny, func(cur []string) ([]string, error) {
				for _, c := range add {
					if !slices.ContainsFunc(cur, func(x string) bool { return canonicalCIDR(x) == c }) {
						cur = append(cur, c)
					}
				}
				return cur, nil
			})
		},
	}
	cmd.Flags().BoolVar(&allowAny, "allow-any", false, "allow 0.0.0.0/0, ::/0 or networks that together cover a family, which open the API to every IPv4 or IPv6 address")
	return cmd
}

func (a *app) networkRemoveCmd() *cobra.Command {
	var allowAny bool
	cmd := &cobra.Command{
		Use:     "remove <cluster> <cidr>...",
		Aliases: []string{"deny"},
		Short:   "Remove networks from a cluster's authorized networks",
		Args:    cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Entries are taken as stored, not unmapped: removing the mapped
			// spelling of a dead entry must not also take the working IPv4
			// entry with it. An argument that does not parse names a stored
			// entry that does not either, exactly as  show  lists it.
			var drop, raw []string
			for _, s := range args[1:] {
				k := canonicalCIDR(s)
				if _, err := parsePrefix(s); err != nil {
					raw = append(raw, k)
				}
				drop = append(drop, k)
			}
			return a.updateNetwork(cmd, args[0], allowAny, func(cur []string) ([]string, error) {
				for _, k := range raw {
					if !slices.ContainsFunc(cur, func(c string) bool { return canonicalCIDR(c) == k }) {
						return nil, fmt.Errorf("%q is neither a CIDR, an IP address nor an entry of the cluster's authorized networks", k)
					}
				}
				return slices.DeleteFunc(cur, func(c string) bool {
					if slices.Contains(drop, canonicalCIDR(c)) {
						return true
					}
					// Removing 10.0.0.1 also drops a dead ::ffff:10.0.0.1. Unmapped
					// here rather than by parseCIDR, whose refusals (0.0.0.0/8, the
					// unspecified address) are for input, not for stored entries.
					p, err := parsePrefix(c)
					if err != nil {
						return false
					}
					u, ok := unmapPrefix(p)
					return ok && slices.Contains(drop, u.String())
				}), nil
			})
		},
	}
	cmd.Flags().BoolVar(&allowAny, "allow-any", false, "allow removing the last network, which opens the API to every address")
	return cmd
}

func (a *app) networkSetCmd() *cobra.Command {
	var allowAny bool
	cmd := &cobra.Command{
		Use:   "set <cluster> [cidr...]",
		Short: "Replace a cluster's authorized networks",
		Long: `Replace a cluster's authorized networks with the list given. With no
networks and --allow-any, the API accepts every address. 0.0.0.0/0, ::/0 and
networks that together cover a whole family need --allow-any too, unless the
cluster already admits every address of that family.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			set, err := normalizeCIDRs(args[1:])
			if err != nil {
				return err
			}
			if len(set) == 0 && !allowAny {
				return fmt.Errorf("give at least one network, or --allow-any to accept every address")
			}
			return a.updateNetwork(cmd, args[0], allowAny, func([]string) ([]string, error) { return set, nil })
		},
	}
	cmd.Flags().BoolVar(&allowAny, "allow-any", false, "allow no networks, 0.0.0.0/0, ::/0 or networks that together cover a family, which open the API to every address")
	return cmd
}
