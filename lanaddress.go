package main

import (
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// 音箱拉流地址挑选：Windows 上第一个 IPv4 常是 VMware/VirtualBox/Hyper-V/WSL
// 等虚拟网卡地址（如 192.168.7.1），音箱根本连不上。按网卡名/MAC/地址段打分，
// 物理网卡优先，虚拟网卡只作兜底。挑选逻辑做成纯函数便于单测。
// 与 lxserver lanAddress.ts 同一教训（2026-12-11 虚拟网卡误选）。

var virtualAdapterRe = regexp.MustCompile(`(?i)vethernet|wsl|hyper-?v|vmware|vmnet|virtualbox|host-only|virtual|tailscale|zerotier|docker|wireguard|openvpn|anyconnect|forticlient|clash|mihomo|sing-box|\bvpn\b|\btap\b|\btun\b|loopback|bluetooth|虚拟|蓝牙`)
var physicalAdapterRe = regexp.MustCompile(`(?i)wi-?fi|wlan|ethernet|以太网|无线|realtek|intel|broadcom|qualcomm|mediatek|killer`)

// 虚拟化厂商 MAC OUI 前缀（小写冒号格式前 3 字节）。
var virtualMACPrefixes = []string{
	"00:50:56", "00:0c:29", "00:05:69", // VMware
	"08:00:27", // VirtualBox
	"00:15:5d", // Hyper-V
	"00:16:3e", // Xen
	"52:54:00", // QEMU/KVM
	"02:42",    // Docker bridge
}

type lanCandidate struct {
	Name  string
	IP    string
	Score int
}

// scoreLanCandidate 给单个网卡地址打分；不可用地址返回 ok=false。
// egressIP 是默认路由出口地址（可为空），命中说明是真正上网的那张网卡。
func scoreLanCandidate(name, mac string, ip net.IP, egressIP string) (int, bool) {
	ip4 := ip.To4()
	if ip4 == nil || ip4.IsLoopback() || ip4.IsUnspecified() || ip4.IsLinkLocalUnicast() || ip4.IsMulticast() {
		return 0, false
	}
	a, b := int(ip4[0]), int(ip4[1])
	score := 0
	switch {
	case a == 192 && b == 168:
		score += 300
	case a == 10:
		score += 200
	case a == 172 && b >= 16 && b <= 31:
		score += 100
	case a == 100 && b >= 64 && b <= 127: // CGNAT/Tailscale 段
		score += 10
	default:
		score += 50 // 公网地址也可能可用，但不如局域网段
	}
	if virtualAdapterRe.MatchString(name) {
		score -= 1000
	} else if physicalAdapterRe.MatchString(name) {
		score += 100
	}
	mac = strings.ToLower(mac)
	for _, prefix := range virtualMACPrefixes {
		if strings.HasPrefix(mac, prefix) {
			score -= 1000
			break
		}
	}
	// .1 通常是路由器或虚拟网卡的宿主机网关（如 VMware 192.168.7.1），
	// 真实电脑很少拿到 .1；只扣分不排除，静态 .1 的物理网卡仍可胜出。
	if ip4[3] == 1 {
		score -= 150
	}
	if egressIP != "" && ip4.String() == egressIP {
		score += 500
	}
	return score, true
}

// pickLanCandidate 从候选里挑分最高的；没有候选返回空。
func pickLanCandidate(candidates []lanCandidate) (lanCandidate, bool) {
	if len(candidates) == 0 {
		return lanCandidate{}, false
	}
	sorted := append([]lanCandidate(nil), candidates...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Score != sorted[j].Score {
			return sorted[i].Score > sorted[j].Score
		}
		if sorted[i].Name != sorted[j].Name {
			return sorted[i].Name < sorted[j].Name
		}
		return sorted[i].IP < sorted[j].IP
	})
	return sorted[0], true
}

// egressAddress 用 UDP 路由查询拿默认路由出口地址，不真正发包；
// 无默认路由（纯局域网）时返回空，靠打分兜底。
func egressAddress() string {
	conn, err := net.Dial("udp4", "8.8.8.8:80")
	if err != nil {
		return ""
	}
	defer conn.Close()
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP != nil {
		return addr.IP.String()
	}
	return ""
}

// detectLanAddress 枚举网卡并挑音箱最可能连得上的地址，同时返回全部候选供日志。
func detectLanAddress() (lanCandidate, []lanCandidate, bool) {
	egress := egressAddress()
	interfaces, err := net.Interfaces()
	if err != nil {
		return lanCandidate{}, nil, false
	}
	var candidates []lanCandidate
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ip, _, err := net.ParseCIDR(addr.String())
			if err != nil {
				continue
			}
			score, ok := scoreLanCandidate(iface.Name, iface.HardwareAddr.String(), ip, egress)
			if !ok {
				continue
			}
			candidates = append(candidates, lanCandidate{Name: iface.Name, IP: ip.To4().String(), Score: score})
		}
	}
	best, ok := pickLanCandidate(candidates)
	return best, candidates, ok
}

func localAddress() string {
	best, _, ok := detectLanAddress()
	if !ok {
		return ""
	}
	return best.IP
}

// resolveStreamBase 决定音箱拉流基地址，优先级：
// STREAM_HOST 环境变量 > -public/PUBLIC_URL > 自动识别（返回空 base 表示走自动）。
func resolveStreamBase(streamHost, public string, lanPort int) (base, source string) {
	if sh := strings.TrimSpace(streamHost); sh != "" {
		switch {
		case strings.Contains(sh, "://"):
			return strings.TrimRight(sh, "/"), "STREAM_HOST"
		default:
			if _, _, err := net.SplitHostPort(sh); err == nil {
				return "http://" + sh, "STREAM_HOST"
			}
			return "http://" + sh + ":" + strconv.Itoa(lanPort), "STREAM_HOST"
		}
	}
	if p := strings.TrimRight(strings.TrimSpace(public), "/"); p != "" {
		return p, "-public/PUBLIC_URL"
	}
	return "", "自动识别"
}
