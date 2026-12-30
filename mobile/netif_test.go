package mobile

import (
	"net"
	"net/netip"
	"sort"
	"testing"
)

func TestFilterActivePrivateIPv4(t *testing.T) {
	ipNet := func(cidr string) *net.IPNet {
		t.Helper()
		ip, network, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		return &net.IPNet{IP: ip, Mask: network.Mask}
	}
	rawAddrs := []net.Addr{
		ipNet("10.0.0.2/24"),
		ipNet("10.0.0.1/8"),
		ipNet("10.0.0.2/16"),
		ipNet("172.16.0.1/16"),
		ipNet("172.31.255.254/12"),
		ipNet("192.168.1.20/24"),
		ipNet("100.64.0.1/10"),
		ipNet("100.127.255.254/10"),
		&net.IPAddr{IP: net.ParseIP("192.168.2.3")},
		ipNet("172.15.255.255/16"),
		ipNet("172.32.0.1/16"),
		ipNet("192.169.0.1/24"),
		ipNet("100.63.255.255/10"),
		ipNet("100.128.0.1/10"),
		ipNet("127.0.0.1/8"),
		ipNet("0.0.0.0/0"),
		ipNet("224.0.0.1/4"),
		ipNet("169.254.1.1/16"),
		ipNet("198.18.0.1/15"),
		ipNet("198.19.255.254/15"),
		ipNet("2001:db8::1/64"),
		ipNet("fe80::1/64"),
		ipNet("::1/128"),
		(*net.IPNet)(nil),
		(*net.IPAddr)(nil),
	}
	got := filterActivePrivateIPv4(rawAddrs)
	want := []netip.Addr{
		netip.MustParseAddr("10.0.0.1"),
		netip.MustParseAddr("10.0.0.2"),
		netip.MustParseAddr("100.64.0.1"),
		netip.MustParseAddr("100.127.255.254"),
		netip.MustParseAddr("172.16.0.1"),
		netip.MustParseAddr("172.31.255.254"),
		netip.MustParseAddr("192.168.1.20"),
		netip.MustParseAddr("192.168.2.3"),
	}
	sort.Slice(want, func(i, j int) bool {
		return want[i].Compare(want[j]) < 0
	})
	if len(got) != len(want) {
		t.Fatalf("filterActivePrivateIPv4() = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("filterActivePrivateIPv4()[%d] = %v, want %v (all=%v)", index, got[index], want[index], got)
		}
	}
}

func TestListActivePrivateIPv4ReturnsFilteredSnapshot(t *testing.T) {
	addrs, err := listActivePrivateIPv4()
	if err != nil {
		t.Fatalf("listActivePrivateIPv4() error = %v", err)
	}
	for index, addr := range addrs {
		if !isActivePrivateIPv4(addr) {
			t.Fatalf("listActivePrivateIPv4() returned disallowed addr %v", addr)
		}
		if index > 0 && addrs[index-1].Compare(addr) >= 0 {
			t.Fatalf("listActivePrivateIPv4() not strictly sorted: %v", addrs)
		}
	}
}
