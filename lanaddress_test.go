package main

import (
	"net"
	"testing"
)

func candidate(t *testing.T, name, mac, ip, egress string) lanCandidate {
	t.Helper()
	score, ok := scoreLanCandidate(name, mac, net.ParseIP(ip), egress)
	if !ok {
		t.Fatalf("scoreLanCandidate(%q, %q) not ok", name, ip)
	}
	return lanCandidate{Name: name, IP: ip, Score: score}
}

func TestPickLanAddressPrefersPhysicalOverVMware(t *testing.T) {
	// 用户实证场景：VMware 虚拟网卡 192.168.7.1 排在前面被误选。
	candidates := []lanCandidate{
		candidate(t, "VMware Network Adapter VMnet8", "00:50:56:c0:00:08", "192.168.7.1", ""),
		candidate(t, "Wi-Fi", "a4:83:e7:11:22:33", "192.168.0.106", ""),
	}
	best, ok := pickLanCandidate(candidates)
	if !ok || best.IP != "192.168.0.106" {
		t.Fatalf("best = %+v ok=%v, want Wi-Fi 192.168.0.106", best, ok)
	}
}

func TestPickLanAddressVirtualOnlyFallsBack(t *testing.T) {
	candidates := []lanCandidate{
		candidate(t, "vEthernet (WSL)", "00:15:5d:01:02:03", "172.21.224.1", ""),
	}
	best, ok := pickLanCandidate(candidates)
	if !ok || best.IP != "172.21.224.1" {
		t.Fatalf("best = %+v ok=%v, want virtual fallback", best, ok)
	}
}

func TestScoreLanCandidateEgressBoost(t *testing.T) {
	// 两张物理网卡时，默认路由出口那张胜出。
	candidates := []lanCandidate{
		candidate(t, "以太网", "a4:83:e7:11:22:33", "192.168.1.50", "192.168.0.106"),
		candidate(t, "Wi-Fi", "a4:83:e7:44:55:66", "192.168.0.106", "192.168.0.106"),
	}
	best, _ := pickLanCandidate(candidates)
	if best.IP != "192.168.0.106" {
		t.Fatalf("best = %+v, want egress Wi-Fi", best)
	}
}

func TestScoreLanCandidateRejectsUnusable(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "169.254.1.2", "0.0.0.0", "::1", "224.0.0.1"} {
		if _, ok := scoreLanCandidate("Wi-Fi", "", net.ParseIP(ip), ""); ok {
			t.Errorf("scoreLanCandidate(%q) ok, want rejected", ip)
		}
	}
}

func TestScoreLanCandidateVirtualNamesAndMAC(t *testing.T) {
	physical := candidate(t, "Ethernet", "a4:83:e7:11:22:33", "192.168.0.106", "")
	for _, name := range []string{
		"VirtualBox Host-Only Network", "vEthernet (Default Switch)", "Tailscale",
		"Docker Desktop", "以太网 2", "VMware Network Adapter VMnet1",
	} {
		virtual := candidate(t, name, "a4:83:e7:11:22:33", "192.168.0.107", "")
		if name == "以太网 2" {
			continue // 名字像物理网卡，靠 MAC/出口区分
		}
		if virtual.Score >= physical.Score {
			t.Errorf("%q score %d >= physical %d", name, virtual.Score, physical.Score)
		}
	}
	// 名字伪装成物理网卡但 MAC 是 Hyper-V OUI，仍应扣分。
	spoofed := candidate(t, "以太网 2", "00:15:5d:01:02:03", "192.168.0.107", "")
	if spoofed.Score >= physical.Score {
		t.Errorf("hyper-v MAC score %d >= physical %d", spoofed.Score, physical.Score)
	}
	// .1 网关地址扣分：同名物理网卡 .106 胜 .1。
	gateway := candidate(t, "Wi-Fi", "a4:83:e7:11:22:33", "192.168.0.1", "")
	if gateway.Score >= physical.Score {
		t.Errorf(".1 score %d >= .106 score %d", gateway.Score, physical.Score)
	}
}

func TestResolveStreamBasePrecedence(t *testing.T) {
	cases := []struct {
		streamHost, public string
		wantBase           string
	}{
		{"192.168.0.106", "http://10.0.0.2:9529", "http://192.168.0.106:9529"}, // STREAM_HOST 最高
		{"192.168.0.106:9529", "", "http://192.168.0.106:9529"},
		{"http://192.168.0.106:9529/", "", "http://192.168.0.106:9529"},
		{"", "http://10.0.0.2:9529/", "http://10.0.0.2:9529"},
		{"", "", ""}, // 自动识别
	}
	for _, tc := range cases {
		base, _ := resolveStreamBase(tc.streamHost, tc.public, 9529)
		if base != tc.wantBase {
			t.Errorf("resolveStreamBase(%q, %q) = %q, want %q", tc.streamHost, tc.public, base, tc.wantBase)
		}
	}
}
