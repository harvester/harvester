package console

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/vishvananda/netlink"
)

func Test_isDefaultRoute(t *testing.T) {
	tests := []struct {
		name     string
		route    netlink.Route
		expected bool
	}{
		{
			name: "nil destination returns true",
			route: netlink.Route{
				Dst: nil,
			},
			expected: true,
		},
		{
			name: "destination with zero mask bits returns true",
			route: netlink.Route{
				Dst: &net.IPNet{
					IP:   net.ParseIP("0.0.0.0"),
					Mask: net.CIDRMask(0, 32),
				},
			},
			expected: true,
		},
		{
			name: "destination with non-zero mask bits returns false",
			route: netlink.Route{
				Dst: &net.IPNet{
					IP:   net.ParseIP("192.168.1.0"),
					Mask: net.CIDRMask(24, 32),
				},
			},
			expected: false,
		},
		{
			name: "destination with /8 mask returns false",
			route: netlink.Route{
				Dst: &net.IPNet{
					IP:   net.ParseIP("10.0.0.0"),
					Mask: net.CIDRMask(8, 32),
				},
			},
			expected: false,
		},
		{
			name: "destination with /16 mask returns false",
			route: netlink.Route{
				Dst: &net.IPNet{
					IP:   net.ParseIP("172.16.0.0"),
					Mask: net.CIDRMask(16, 32),
				},
			},
			expected: false,
		},
		{
			name: "destination with nil mask returns false",
			route: netlink.Route{
				Dst: &net.IPNet{
					IP:   net.ParseIP("192.168.1.0"),
					Mask: nil,
				},
			},
			expected: false,
		},
		{
			name: "IPv6 destination with zero mask bits returns true",
			route: netlink.Route{
				Dst: &net.IPNet{
					IP:   net.ParseIP("::"),
					Mask: net.CIDRMask(0, 128),
				},
			},
			expected: true,
		},
		{
			name: "IPv6 destination with non-zero mask bits returns false",
			route: netlink.Route{
				Dst: &net.IPNet{
					IP:   net.ParseIP("2001:db8::"),
					Mask: net.CIDRMask(64, 128),
				},
			},
			expected: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := isDefaultRoute(tc.route)
			if result != tc.expected {
				t.Errorf("isDefaultRoute() = %v, expected %v", result, tc.expected)
			}
		})
	}
}

func Test_getNICSpeed(t *testing.T) {
	dir := t.TempDir()
	orig := sysClassNetPath
	sysClassNetPath = dir
	t.Cleanup(func() { sysClassNetPath = orig })

	write := func(nic, content string) {
		if err := os.MkdirAll(filepath.Join(dir, nic), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, nic, "speed"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("eno1", "25000\n")
	write("eno2", "-1\n")
	write("eno3", "4294967295\n")
	write("eno4", "garbage\n")

	tests := []struct {
		nic      string
		expected int
	}{
		{"eno1", 25000},
		{"eno2", 0},
		{"eno3", 0},
		{"eno4", 0},
		{"missing", 0},
	}
	for _, tt := range tests {
		t.Run(tt.nic, func(t *testing.T) {
			if got := getNICSpeed(tt.nic); got != tt.expected {
				t.Errorf("getNICSpeed(%q) = %d, want %d", tt.nic, got, tt.expected)
			}
		})
	}
}

func Test_formatLinkSpeed(t *testing.T) {
	tests := map[int]string{
		0:      "",
		-1:     "",
		10:     "10 Mb/s",
		100:    "100 Mb/s",
		1000:   "1 Gb/s",
		2500:   "2.5 Gb/s",
		10000:  "10 Gb/s",
		25000:  "25 Gb/s",
		100000: "100 Gb/s",
	}
	for in, expected := range tests {
		if got := formatLinkSpeed(in); got != expected {
			t.Errorf("formatLinkSpeed(%d) = %q, want %q", in, got, expected)
		}
	}
}

func Test_nicOptionText(t *testing.T) {
	if got := nicOptionText("eno1", "aa:bb:cc:dd:ee:ff", "up", 25000); got != "eno1(aa:bb:cc:dd:ee:ff, up, 25 Gb/s)" {
		t.Errorf("unexpected text with speed: %q", got)
	}
	if got := nicOptionText("eno2", "aa:bb:cc:dd:ee:00", "down", 0); got != "eno2(aa:bb:cc:dd:ee:00, down)" {
		t.Errorf("unexpected text without speed: %q", got)
	}
}
