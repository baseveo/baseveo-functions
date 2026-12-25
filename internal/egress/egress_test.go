package egress

import (
	"net/netip"
	"testing"
)

func TestPublic(t *testing.T) {
	for _, address := range []string{"1.1.1.1", "93.184.215.14", "2606:4700:4700::1111", "::ffff:1.1.1.1"} {
		if !public(netip.MustParseAddr(address)) {
			t.Errorf("%s must be allowed", address)
		}
	}
	for _, address := range []string{
		"0.0.0.0", "10.1.2.3", "100.64.0.1", "127.0.0.1", "169.254.169.254", "172.17.0.1", "192.168.0.1", "198.18.0.1", "224.0.0.1", "255.255.255.255",
		"::", "::1", "::ffff:127.0.0.1", "::ffff:169.254.169.254", "fc00::1", "fd00:ec2::254", "fe80::1", "fe80::1%eth0", "ff02::1",
		"64:ff9b::a00:1", "2001::1", "2001:db8::1", "2002:a00:1::", "::10.0.0.1",
	} {
		if public(netip.MustParseAddr(address)) {
			t.Errorf("%s must be refused", address)
		}
	}
}
