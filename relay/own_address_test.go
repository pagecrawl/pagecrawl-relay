package relay

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
)

// fakeInterfaces makes the guard see the given interface addresses (CIDR
// notation) instead of this machine's, and forgets learned exit addresses, for
// the length of one test.
func fakeInterfaces(t *testing.T, cidrs ...string) {
	t.Helper()
	var addrs []net.Addr
	for _, cidr := range cidrs {
		ip, network, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		network.IP = ip
		addrs = append(addrs, network)
	}
	oldInterfaces := interfaceAddrs
	interfaceAddrs = func() ([]net.Addr, error) { return addrs, nil }
	forgetExitAddresses()
	t.Cleanup(func() {
		interfaceAddrs = oldInterfaces
		forgetExitAddresses()
	})
}

func forgetExitAddresses() {
	exitAddresses.Lock()
	exitAddresses.addrs = nil
	exitAddresses.Unlock()
}

// fakeLookup answers every name with the given addresses.
func fakeLookup(t *testing.T, answers ...string) {
	t.Helper()
	oldLookup := lookupIPAddr
	lookupIPAddr = func(context.Context, string) ([]net.IPAddr, error) {
		out := make([]net.IPAddr, 0, len(answers))
		for _, answer := range answers {
			out = append(out, net.IPAddr{IP: net.ParseIP(answer)})
		}
		return out, nil
	}
	t.Cleanup(func() { lookupIPAddr = oldLookup })
}

func TestGuardRefusesThisMachinesOwnAddresses(t *testing.T) {
	fakeInterfaces(t,
		"203.0.113.7/32",      // a public IPv4 on this machine, such as a server's
		"2001:db8:1:2::10/64", // the host's IPv6 global address (SLAAC)
		"2001:db8:9:9::5/128", // DHCPv6 reports a /128, the LAN is still the /64
		"198.51.100.20/24",    // a public IPv4 office LAN
		"192.168.1.20/24",     // the usual private LAN, refused anyway
		"fe80::1/64",          // link-local
	)

	for _, host := range []string{
		"203.0.113.7",          // this machine
		"::ffff:203.0.113.7",   // the same address, IPv4-mapped
		"2001:db8:1:2::10",     // this machine over IPv6
		"2001:db8:1:2::abcd",   // a NAS or printer beside it in the /64
		"2001:db8:1:2:ffff::1", // anywhere in that /64
		"2001:db8:9:9::1234",   // the /64 around a /128 interface address
		"198.51.100.1",         // the office LAN's router
		"198.51.100.254",       // another device on it
	} {
		for _, port := range []int{80, 443, 8123} {
			if _, err := resolveAllowed(host, port); !Refused(err) {
				t.Errorf("%s:%d must be refused, got %v", host, port, err)
			}
		}
	}
}

func TestGuardStillAllowsPublicSitesBesideOwnAddresses(t *testing.T) {
	fakeInterfaces(t,
		"203.0.113.7/32",
		"2001:db8:1:2::10/64",
		"192.0.2.10/16", // a wide reported network is not taken as the LAN
	)

	for _, host := range []string{
		"203.0.113.8",          // the next address over, not this machine
		"2001:db8:1:3::10",     // the next /64
		"2606:4700:4700::1111", // an ordinary public IPv6 site
		"8.8.8.8",
		"192.0.200.1", // inside the /16 but outside its /24
	} {
		if _, err := resolveAllowed(host, 443); err != nil {
			t.Errorf("%s must stay reachable, got %v", host, err)
		}
	}
}

func TestGuardRefusesNamesResolvingToOwnAddresses(t *testing.T) {
	fakeInterfaces(t, "2001:db8:1:2::10/64")
	rememberExitAddress("203.0.113.50")

	// A public-looking name pointed at the router or a LAN neighbour (a redirect,
	// or a rebinding answer) is refused like the literal.
	fakeLookup(t, "203.0.113.50", "2001:db8:1:2::99")
	if _, err := resolveAllowedContext(context.Background(), "public-looking.example", 80); !Refused(err) {
		t.Fatalf("a name answering only with own addresses must be refused, got %v", err)
	}

	// Mixed answers keep only the public address that is not ours.
	fakeLookup(t, "203.0.113.50", "203.0.113.51")
	addrs, err := resolveAllowedContext(context.Background(), "public-looking.example", 443)
	if err != nil {
		t.Fatal(err)
	}
	if len(addrs) != 1 || addrs[0].String() != "203.0.113.51" {
		t.Fatalf("expected only 203.0.113.51, got %v", addrs)
	}
}

func TestGuardRefusesLearnedExitAddress(t *testing.T) {
	fakeInterfaces(t, "192.168.1.20/24")

	// Before the self-check learns it, the router's public address is just a
	// public address.
	if _, err := resolveAllowed("203.0.113.50", 80); err != nil {
		t.Fatalf("unexpected refusal before the exit address is known: %v", err)
	}

	rememberExitAddress(" 203.0.113.50\n") // as the address service answers
	for _, host := range []string{"203.0.113.50", "::ffff:203.0.113.50"} {
		if _, err := resolveAllowed(host, 80); !Refused(err) {
			t.Errorf("%s is this network's exit and must be refused, got %v", host, err)
		}
	}

	rememberExitAddress("2001:db8:5::1")
	if _, err := resolveAllowed("2001:db8:5::1", 8123); !Refused(err) {
		t.Errorf("an IPv6 exit address must be refused, got %v", err)
	}
	// Only the exit address itself: its neighbours are other people's.
	if _, err := resolveAllowed("2001:db8:5::2", 443); err != nil {
		t.Errorf("a neighbour of the exit address must stay reachable, got %v", err)
	}

	rememberExitAddress("not an address")
	if _, err := resolveAllowed("8.8.8.8", 443); err != nil {
		t.Errorf("a junk answer must not change the guard, got %v", err)
	}
}

func TestExitAddressMemoryIsBounded(t *testing.T) {
	fakeInterfaces(t)
	for i := 1; i <= exitAddressLimit+3; i++ {
		rememberExitAddress(netip.AddrFrom4([4]byte{203, 0, 113, byte(i)}).String())
	}
	rememberExitAddress("203.0.113.5") // already known, not added again

	exitAddresses.Lock()
	count := len(exitAddresses.addrs)
	exitAddresses.Unlock()
	if count != exitAddressLimit {
		t.Fatalf("expected %d remembered exit addresses, got %d", exitAddressLimit, count)
	}
	// The newest are kept, the oldest dropped.
	if _, err := resolveAllowed("203.0.113.11", 443); !Refused(err) {
		t.Errorf("the newest exit address must be refused, got %v", err)
	}
	if _, err := resolveAllowed("203.0.113.1", 443); err != nil {
		t.Errorf("the oldest exit address must have been dropped, got %v", err)
	}
}

func TestGuardWorksWhenInterfacesCannotBeListed(t *testing.T) {
	// Android does not let apps list interfaces. The relay must keep working there,
	// with the other checks still in place.
	oldInterfaces := interfaceAddrs
	interfaceAddrs = func() ([]net.Addr, error) { return nil, errors.New("permission denied") }
	forgetExitAddresses()
	t.Cleanup(func() {
		interfaceAddrs = oldInterfaces
		forgetExitAddresses()
	})

	if _, err := resolveAllowed("203.0.113.10", 443); err != nil {
		t.Fatalf("public address refused when interfaces are unknown: %v", err)
	}
	if _, err := resolveAllowed("192.168.1.1", 443); !Refused(err) {
		t.Fatalf("private address allowed when interfaces are unknown: %v", err)
	}
	rememberExitAddress("203.0.113.50")
	if _, err := resolveAllowed("203.0.113.50", 80); !Refused(err) {
		t.Fatalf("the exit address must still be refused: %v", err)
	}
}

func TestOwnNetworksIgnoresLoopbackPrefix(t *testing.T) {
	// The /64 around ::1 would cover the IPv4-compatible block; only the exact
	// loopback addresses are taken from loopback interfaces.
	fakeInterfaces(t, "::1/128", "127.0.0.1/8")
	for _, prefix := range ownNetworks() {
		if prefix.Bits() != prefix.Addr().BitLen() {
			t.Errorf("loopback produced a network prefix %s", prefix)
		}
	}
}
