package cli

import (
	"errors"
	"fmt"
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
API. An empty list accepts every address; credentials still apply.

A bare address is taken as a single host (/32 or /128). The API matches
IPv4 clients against IPv4 networks, so allow and set read an IPv4-mapped
IPv6 form (::ffff:10.0.0.1, ::ffff:10.0.0.0/120) as the IPv4 network it
spells (10.0.0.1/32, 10.0.0.0/24), and refuse a mapped prefix of /96 or
shorter. remove takes an entry as  show  lists it: removing 10.0.0.1 also
drops a stored ::ffff:10.0.0.1, while removing ::ffff:10.0.0.1 drops only
that entry.

allow and set refuse 0.0.0.0/0 and ::/0 without --allow-any, as they open
the API to every IPv4 or IPv6 address, and warn about any other IPv4 network
shorter than /8 or IPv6 network shorter than /16.`,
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

// networkArgs normalizes the networks given to allow or set, and warns about
// each one broadNetwork flags: it admits a large share of the internet, which
// is rarely meant (::ffff:203.0.113.7/97 reads as 128.0.0.0/1). A /0 gets no
// warning: updateNetwork refuses one that opens the API further without
// --allow-any, and lets one through silently when the cluster already admits
// it (stored, or an empty list) or --allow-any is given.
func (a *app) networkArgs(in []string) ([]string, error) {
	out, err := normalizeCIDRs(in)
	if err != nil {
		return nil, err
	}
	for _, c := range out {
		// normalizeCIDRs returns canonical prefixes only.
		if p := netip.MustParsePrefix(c); p.Bits() > 0 && broadNetwork(p) {
			fmt.Fprintf(a.errOut, "Warning: %s admits 1/%d of all %s addresses.\n", c, 1<<p.Bits(), family(p))
		}
	}
	return out, nil
}

// opensToAll says how next would open the API to every address that cur does
// not already admit: by being empty where cur is not, or by holding a /0
// (0.0.0.0/0 or ::/0) that cur lacks. It returns "" when next opens nothing
// new. updateNetwork refuses such a change without --allow-any.
func opensToAll(cur, next []string) string {
	if len(cur) == 0 {
		// An empty list already admits every address: next can only narrow it.
		return ""
	}
	if len(next) == 0 {
		return "leaves no authorized networks, which opens the API to every address"
	}
	for _, c := range next {
		k := canonicalCIDR(c)
		if p, err := netip.ParsePrefix(k); err == nil && p.Bits() == 0 &&
			!slices.ContainsFunc(cur, func(x string) bool { return canonicalCIDR(x) == k }) {
			return fmt.Sprintf("adds %s, which opens the API to every %s address", k, family(p))
		}
	}
	return ""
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
	ip, err := netip.ParseAddr(s)
	if err != nil {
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
func parseCIDR(s string) (string, error) {
	p, err := parsePrefix(s)
	if err != nil {
		return "", err
	}
	if ip := p.Addr(); ip.Is4In6() {
		if p.Bits() <= 96 {
			msg := fmt.Sprintf("%q is an IPv4-mapped address with a /%d prefix, which as IPv6 is the network %s, not an IPv4 network; give the IPv4 network instead", strings.TrimSpace(s), p.Bits(), p.Masked())
			// Suggest the network the IPv4 length names, or the bare address
			// for a longer one, but never a network broadNetwork flags.
			example := netip.PrefixFrom(ip.Unmap(), min(p.Bits(), 32)).Masked()
			switch {
			case p.Bits() > 32:
				return "", fmt.Errorf("%s, such as %s", msg, ip.Unmap())
			case broadNetwork(example):
				return "", errors.New(msg)
			}
			return "", fmt.Errorf("%s, such as %s", msg, example)
		}
		p = netip.PrefixFrom(ip.Unmap(), p.Bits()-96)
	}
	return p.Masked().String(), nil
}

// canonicalCIDR is the key an entry the API already stores compares by: its
// masked form, or s itself when it does not parse. It does not unmap, unlike
// parseCIDR: a stored ::ffff:10.0.0.1/128 matches no client, so it is not the
// same network as 10.0.0.1/32, and allow or set of the IPv4 form must still
// write it.
func canonicalCIDR(s string) string {
	if p, err := parsePrefix(s); err == nil {
		return p.Masked().String()
	}
	return s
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
func (a *app) updateNetwork(cmd *cobra.Command, ref string, allowAny bool, edit func([]string) []string) error {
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
	next := edit(slices.Clone(cur.AuthorizedCidrs))
	if why := opensToAll(cur.AuthorizedCidrs, next); why != "" && !allowAny {
		return fmt.Errorf("this change to cluster %s %s; pass --allow-any if that is what you want", cl.Name, why)
	}
	if sameCIDRSet(next, cur.AuthorizedCidrs) {
		fmt.Fprintln(a.errOut, "No change.")
		return a.printNetwork(*cur)
	}
	u, err := c.UpsertClusterNetworkWithResponse(ctx, org, cl.Id, client.UpsertClusterNetworkRequest{
		AuthorizedCidrs:    next,
		ApiServerRateLimit: cur.ApiServerRateLimit,
	})
	if err := check(u, err, 200); err != nil {
		return err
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
			add, err := a.networkArgs(args[1:])
			if err != nil {
				return err
			}
			return a.updateNetwork(cmd, args[0], allowAny, func(cur []string) []string {
				for _, c := range add {
					if !slices.ContainsFunc(cur, func(x string) bool { return canonicalCIDR(x) == c }) {
						cur = append(cur, c)
					}
				}
				return cur
			})
		},
	}
	cmd.Flags().BoolVar(&allowAny, "allow-any", false, "allow 0.0.0.0/0 or ::/0, which opens the API to every IPv4 or IPv6 address")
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
			// entry with it.
			var drop []string
			for _, s := range args[1:] {
				if _, err := parsePrefix(s); err != nil {
					return err
				}
				drop = append(drop, canonicalCIDR(s))
			}
			return a.updateNetwork(cmd, args[0], allowAny, func(cur []string) []string {
				return slices.DeleteFunc(cur, func(c string) bool {
					if slices.Contains(drop, canonicalCIDR(c)) {
						return true
					}
					// Removing 10.0.0.1 also drops a dead ::ffff:10.0.0.1.
					k, err := parseCIDR(c)
					return err == nil && slices.Contains(drop, k)
				})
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
networks and --allow-any, the API accepts every address. 0.0.0.0/0 and ::/0
need --allow-any too.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			set, err := a.networkArgs(args[1:])
			if err != nil {
				return err
			}
			if len(set) == 0 && !allowAny {
				return fmt.Errorf("give at least one network, or --allow-any to accept every address")
			}
			return a.updateNetwork(cmd, args[0], allowAny, func([]string) []string { return set })
		},
	}
	cmd.Flags().BoolVar(&allowAny, "allow-any", false, "allow no networks, 0.0.0.0/0 or ::/0, which open the API to every address")
	return cmd
}
