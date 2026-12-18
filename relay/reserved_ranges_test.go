package relay

import (
	"net"
	"testing"
)

// The gateway refuses these ranges only when the destination is written as an
// address. A name is resolved here, so for a name that answers with one of them this
// guard is the only check.
var reservedByName = []string{
	"fec0::1",          // deprecated site-local
	"fec0:1:2::abcd",   // anywhere in fec0::/10
	"feff::1",          // top of fec0::/10
	"::7f00:1",         // IPv4-compatible 127.0.0.1
	"::a00:1",          // IPv4-compatible 10.0.0.1
	"::c0a8:101",       // IPv4-compatible 192.168.1.1
	"100::1",           // discard-only
	"100::ffff:ffff:1", // anywhere in 100::/64
	"198.18.0.1",       // benchmarking, bottom of 198.18.0.0/15
	"198.19.255.254",   // benchmarking, top
	"192.0.0.8",        // IETF protocol assignments
	"192.0.0.170",
}

func TestReservedRangesAreRefused(t *testing.T) {
	for _, addr := range reservedByName {
		if !isPrivateIP(net.ParseIP(addr)) {
			t.Errorf("%s must be refused", addr)
		}
	}
}

func TestNamesResolvingToReservedRangesAreRefused(t *testing.T) {
	fakeInterfaces(t)
	for _, addr := range reservedByName {
		fakeLookup(t, addr)
		if _, err := resolveAllowed("reserved.example.com", 443); !Refused(err) {
			t.Errorf("a name answering %s was allowed: %v", addr, err)
		}
	}
}

// The neighbours of those ranges are ordinary public addresses and stay reachable,
// in every form a lookup can return them.
func TestAddressesBesideTheReservedRangesStayReachable(t *testing.T) {
	fakeInterfaces(t)
	for _, addr := range []string{
		"198.17.255.254", // just below 198.18.0.0/15
		"198.20.0.1",     // just above it
		"192.0.1.1",      // just above 192.0.0.0/24
		"8.8.8.8",
		"::ffff:8.8.8.8", // IPv4-mapped public: checked as 8.8.8.8, not as ::/96
		"101::1",         // outside 100::/64
		"2606:4700::1111",
		"2a00:1450:4001::200e",
	} {
		if isPrivateIP(net.ParseIP(addr)) {
			t.Errorf("%s must stay reachable", addr)
		}
		fakeLookup(t, addr)
		if _, err := resolveAllowed("public.example.com", 443); err != nil {
			t.Errorf("a name answering %s was refused: %v", addr, err)
		}
	}
}
