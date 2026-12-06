package gateway

// BUG-0023: the outbound guard blocked the common private ranges but let non-public ranges through
// (the whole 0.0.0.0/8 block, benchmarking 198.18.0.0/15, the documentation nets, reserved 240.0.0.0/4,
// the IETF protocol block, and the IPv6 documentation, discard and NAT64 ranges). None of these is a public
// destination; a webhook address is never legitimately in one of them.

import (
	"errors"
	"net"
	"testing"
)

func TestIsBlockedIP_NonPublicRangesBeyondRFC1918(t *testing.T) {
	blocked := []string{
		// IPv4 "this network" 0.0.0.0/8 (0.0.0.0 alone was already blocked as unspecified)
		"0.0.0.1", "0.1.2.3", "0.255.255.255",
		// IETF protocol assignments 192.0.0.0/24
		"192.0.0.1", "192.0.0.170",
		// documentation nets TEST-NET-1/2/3
		"192.0.2.1", "198.51.100.7", "203.0.113.200",
		// benchmarking 198.18.0.0/15
		"198.18.0.1", "198.19.255.254",
		// reserved 240.0.0.0/4 (255.255.255.255 was already blocked as broadcast)
		"240.0.0.1", "250.1.2.3", "255.255.255.254",
		// IPv6: documentation, discard-only, NAT64 well-known prefix, IPv4-compatible/translated blocks
		"2001:db8::1", "100::1", "64:ff9b::7f00:1", "64:ff9b:1::1",
		// an IPv4-mapped form of a newly blocked IPv4 range
		"::ffff:198.18.0.1", "::ffff:0.1.2.3",
	}
	for _, s := range blocked {
		if !isBlockedIP(net.ParseIP(s)) {
			t.Errorf("%s is not a public address and must be blocked", s)
		}
	}
}

// The ranges next to the new ones stay reachable: blocking too much would break real webhooks.
func TestIsBlockedIP_NeighboursOfTheNewRangesStayPublic(t *testing.T) {
	public := []string{
		"1.0.0.1",          // just above 0.0.0.0/8
		"192.0.1.1",        // between 192.0.0.0/24 and 192.0.2.0/24
		"192.0.3.1",        // above TEST-NET-1
		"198.17.255.255",   // just below 198.18.0.0/15
		"198.20.0.1",       // just above 198.18.0.0/15
		"198.51.99.1",      // below TEST-NET-2
		"198.51.101.1",     // above TEST-NET-2
		"203.0.112.1",      // below TEST-NET-3
		"203.0.114.1",      // above TEST-NET-3
		"223.255.255.255",  // last unicast address below the multicast block
		"2001:4860::8888",  // a real public IPv6 address
		"2001:db9::1",      // just above 2001:db8::/32
		"2606:4700:4700::1111",
	}
	for _, s := range public {
		if isBlockedIP(net.ParseIP(s)) {
			t.Errorf("%s is public and must not be blocked", s)
		}
	}
}

func TestGuard_CheckURLRejectsTheNewLiteralRanges(t *testing.T) {
	g := newTestGuard(fixed("93.184.216.34"), "")
	for _, host := range []string{"0.1.2.3", "198.18.0.1", "192.0.2.10", "240.0.0.1", "[2001:db8::1]", "[64:ff9b::7f00:1]"} {
		if err := g.CheckURL("https://" + host + "/x"); !errors.Is(err, ErrBlockedURL) {
			t.Errorf("literal %s must be blocked, got %v", host, err)
		}
	}
}
