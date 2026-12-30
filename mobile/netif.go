package mobile

import (
	"fmt"
	"net"
	"net/netip"
	"sort"
)

var (
	activePrivateIPv4Prefixes = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("100.64.0.0/10"),
	}
	fakeIPIPv4Prefix = netip.MustParsePrefix("198.18.0.0/15")
)

// listActivePrivateIPv4 扫描当前 UP 接口并返回去重升序的活跃私网 IPv4。
// 任一 UP 接口地址读取失败都会整体报错，避免用不完整快照驱动 listener 增删。
func listActivePrivateIPv4() ([]netip.Addr, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list network interfaces: %w", err)
	}
	rawAddrs := make([]net.Addr, 0)
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		ifaceAddrs, err := iface.Addrs()
		if err != nil {
			return nil, fmt.Errorf("list addresses for interface %s: %w", iface.Name, err)
		}
		rawAddrs = append(rawAddrs, ifaceAddrs...)
	}
	return filterActivePrivateIPv4(rawAddrs), nil
}

// filterActivePrivateIPv4 是 listActivePrivateIPv4 的纯过滤部分，便于单测边界与排序。
func filterActivePrivateIPv4(rawAddrs []net.Addr) []netip.Addr {
	seen := make(map[netip.Addr]struct{})
	result := make([]netip.Addr, 0, len(rawAddrs))
	for _, raw := range rawAddrs {
		addr, ok := ipv4AddrFromNetAddr(raw)
		if !ok || !isActivePrivateIPv4(addr) {
			continue
		}
		if _, duplicate := seen[addr]; duplicate {
			continue
		}
		seen[addr] = struct{}{}
		result = append(result, addr)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Compare(result[j]) < 0
	})
	return result
}

func ipv4AddrFromNetAddr(raw net.Addr) (netip.Addr, bool) {
	var ip net.IP
	switch value := raw.(type) {
	case *net.IPNet:
		if value == nil {
			return netip.Addr{}, false
		}
		ip = value.IP
	case *net.IPAddr:
		if value == nil {
			return netip.Addr{}, false
		}
		ip = value.IP
	default:
		return netip.Addr{}, false
	}
	ipv4 := ip.To4()
	if ipv4 == nil {
		return netip.Addr{}, false
	}
	addr, ok := netip.AddrFromSlice(ipv4)
	if !ok {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func isActivePrivateIPv4(addr netip.Addr) bool {
	if !addr.IsValid() || !addr.Is4() {
		return false
	}
	if addr.IsLoopback() || addr.IsUnspecified() || addr.IsMulticast() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return false
	}
	if fakeIPIPv4Prefix.Contains(addr) {
		return false
	}
	for _, prefix := range activePrivateIPv4Prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}
