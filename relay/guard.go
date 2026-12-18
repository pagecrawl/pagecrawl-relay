package relay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
)

// A policy refusal is worth showing the operator. Ordinary DNS failures can be
// routine filtering of ads or trackers and are logged only in verbose mode.
var errRefused = errors.New("destination refused by policy")

// Refused reports whether err is a policy refusal rather than a lookup failure.
func Refused(err error) bool { return errors.Is(err, errRefused) }

// Selected service ports are denied on this machine, independently of the gateway.
// This is a denylist, not an HTTP-only port policy.
var blockedPorts = map[int]bool{
	22: true, 23: true, 25: true, 135: true, 137: true, 138: true, 139: true,
	445: true, 3389: true, 5432: true, 6379: true, 11211: true, 27017: true,
}

// Translation/tunnel prefixes can reach IPv4 networks hidden inside an IPv6
// address. Refuse the whole prefix, including locally assigned NAT64 addresses.
var blockedNetworks = []netip.Prefix{
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/32"),        // Teredo
	netip.MustParsePrefix("2002::/16"),        // 6to4
	netip.MustParsePrefix("168.63.129.16/32"), // Azure platform services
	// Special-purpose ranges the gateway refuses (if at all) only when the
	// destination is written as an address. A name is resolved here, so for a
	// name that answers with one of them this is the only check.
	netip.MustParsePrefix("::/96"),         // IPv4-compatible (::7f00:1 is 127.0.0.1)
	netip.MustParsePrefix("100::/64"),      // discard-only
	netip.MustParsePrefix("fec0::/10"),     // deprecated site-local, still routed on some LANs
	netip.MustParsePrefix("192.0.0.0/24"),  // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"), // benchmarking, used inside some LANs and VPNs
}

// isPrivateHostname catches the names that never need to leave the machine, before
// any DNS lookup happens.
func isPrivateHostname(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))

	if h == "localhost" || h == "" {
		return true
	}

	for _, suffix := range []string{".local", ".internal", ".localdomain", ".home", ".lan"} {
		if strings.HasSuffix(h, suffix) {
			return true
		}
	}

	return false
}

// isPrivateIP reports whether an address is one the relay must never connect to:
// the operator's own LAN, loopback, link-local (including cloud metadata at
// 169.254.169.254), and the various reserved ranges.
func isPrivateIP(ip net.IP) bool {
	if ip == nil {
		return true // Unparseable means unknown, and unknown means no.
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	for _, prefix := range blockedNetworks {
		if prefix.Contains(addr.Unmap()) {
			return true
		}
	}

	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}

	// Ranges Go's helpers do not classify but which must not be reachable.
	if v4 := ip.To4(); v4 != nil {
		switch {
		case v4[0] == 0: // "this network"
			return true
		case v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127: // CGNAT, common on home ISPs
			return true
		case v4[0] >= 240: // reserved
			return true
		}
	}

	return false
}

// A public address can still lead back into the operator's own network: the
// router answers its WAN address from the inside (hairpin), and on an IPv6 home
// network this machine and every device beside it have global addresses in the
// same /64. So the guard also refuses this machine's own addresses, the on-link
// networks around them, and the public exit address the self-check learned.
//
// interfaceAddrs and lookupIPAddr are replaced in tests.
var (
	interfaceAddrs = net.InterfaceAddrs
	lookupIPAddr   = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return net.DefaultResolver.LookupIPAddr(ctx, host)
	}
)

// Exit addresses outlive a network change on purpose: refusing a public address
// this machine used to leave from costs nothing, forgetting it reopens the router.
// The list is bounded so a roaming laptop cannot grow it without end.
const exitAddressLimit = 8

var exitAddresses struct {
	sync.Mutex
	addrs []netip.Addr
}

// rememberExitAddress records a public address this machine was seen leaving from.
func rememberExitAddress(ip string) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return
	}
	addr = addr.Unmap()

	exitAddresses.Lock()
	defer exitAddresses.Unlock()
	for _, known := range exitAddresses.addrs {
		if known == addr {
			return
		}
	}
	exitAddresses.addrs = append(exitAddresses.addrs, addr)
	if len(exitAddresses.addrs) > exitAddressLimit {
		exitAddresses.addrs = exitAddresses.addrs[len(exitAddresses.addrs)-exitAddressLimit:]
	}
}

// ownNetworks lists the prefixes that lead back to this machine or its LAN. It is
// read for every destination, so an address that changes with the network (DHCP,
// a laptop moving, IPv6 privacy addresses) is never stale.
func ownNetworks() []netip.Prefix {
	exitAddresses.Lock()
	own := make([]netip.Prefix, 0, len(exitAddresses.addrs)+8)
	for _, addr := range exitAddresses.addrs {
		own = append(own, netip.PrefixFrom(addr, addr.BitLen()))
	}
	exitAddresses.Unlock()

	// Some platforms (Android among them) do not let an app list its interfaces.
	// The other checks still apply then; only this extra layer is missing.
	ifaddrs, err := interfaceAddrs()
	if err != nil {
		return own
	}

	for _, ifaddr := range ifaddrs {
		var ip net.IP
		var mask net.IPMask
		switch a := ifaddr.(type) {
		case *net.IPNet:
			ip, mask = a.IP, a.Mask
		case *net.IPAddr:
			ip = a.IP
		default:
			continue
		}
		local, ok := netip.AddrFromSlice(ip)
		if !ok {
			continue
		}
		local = local.Unmap()
		own = append(own, netip.PrefixFrom(local, local.BitLen()))

		// Loopback and link-local are refused already, and the /64 around ::1
		// would also swallow the IPv4-compatible block.
		if local.IsLoopback() || local.IsLinkLocalUnicast() || local.IsUnspecified() {
			continue
		}

		ones, bits := -1, 0
		if mask != nil {
			ones, bits = mask.Size()
			if local.Is4() && bits == 128 {
				ones, bits = ones-96, 32
			}
		}

		if local.Is6() {
			// Home networks hand out /64s, whatever length the interface reports
			// (DHCPv6 often says /128). A reported on-link network wider than that,
			// up to a /48, is the LAN as well.
			if p, err := local.Prefix(64); err == nil {
				own = append(own, p)
			}
			if bits == 128 && ones >= 48 && ones < 64 {
				if p, err := local.Prefix(ones); err == nil {
					own = append(own, p)
				}
			}
			continue
		}

		// A public IPv4 LAN (an office, a server's subnet): its neighbours are the
		// operator's too. Wider networks than a /24 are left alone so a large
		// provider block does not swallow unrelated websites.
		if bits == 32 && ones >= 24 && ones < 32 {
			if p, err := local.Prefix(ones); err == nil {
				own = append(own, p)
			}
		}
	}

	return own
}

// isOwnAddress reports whether ip is in one of the prefixes ownNetworks returned.
func isOwnAddress(ip net.IP, own []netip.Prefix) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	for _, prefix := range own {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// resolveAllowed resolves host and returns the addresses that are safe to dial.
//
// The check is deliberately performed on the RESOLVED addresses rather than on the
// hostname, and the caller then dials one of the returned IPs directly. A name that
// resolves to 192.168.1.1 is refused even though the name itself looks public,
// which is what closes DNS rebinding: the address we validated is the address we
// connect to, with no second lookup in between.
func resolveAllowed(host string, port int) ([]net.IP, error) {
	return resolveAllowedContext(context.Background(), host, port)
}

func resolveAllowedContext(ctx context.Context, host string, port int) ([]net.IP, error) {
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("%w: port %d out of range", errRefused, port)
	}

	if blockedPorts[port] {
		return nil, fmt.Errorf("%w: port %d is not proxyable", errRefused, port)
	}

	if isPrivateHostname(host) {
		return nil, fmt.Errorf("%w: host %q is local", errRefused, host)
	}

	// A literal IP still has to pass; it just needs no lookup.
	if literal := net.ParseIP(host); literal != nil {
		if isPrivateIP(literal) {
			return nil, fmt.Errorf("%w: address %s is private", errRefused, literal)
		}
		if isOwnAddress(literal, ownNetworks()) {
			return nil, fmt.Errorf("%w: address %s is this machine or its network", errRefused, literal)
		}
		return []net.IP{literal}, nil
	}

	resolved, err := lookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", host, err)
	}

	own := ownNetworks()
	allowed := make([]net.IP, 0, len(resolved))
	for _, addr := range resolved {
		if !isPrivateIP(addr.IP) && !isOwnAddress(addr.IP, own) {
			allowed = append(allowed, addr.IP)
		}
	}

	if len(allowed) == 0 {
		// Every answer was private. Refuse rather than trying the next record: this
		// is the shape a rebinding attack takes.
		return nil, fmt.Errorf("%w: host %q resolves only to private addresses", errRefused, host)
	}

	return allowed, nil
}
