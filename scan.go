package main

// Network scan for the admin screen: which computers are switched on, what they are
// called and what they run.
//
// A quick TCP knock on a dozen ports finds most machines (a "connection refused" also
// proves a machine is there). Machines whose firewall drops everything still answer
// ARP, so the ARP table fills in the rest. Names come from NetBIOS (Windows), mDNS
// (Macs) or the router's DNS.

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

type scanHost struct {
	IP      string
	Ports   []int
	MAC     string
	Name    string
	NetBIOS bool
	MDNS    bool
}

func probePorts() []int {
	return []int{agentPort, httpPort, 445, 139, 135, 22, 548, 62078}
}

// scanTargets returns the local IPv4 networks to scan (at most a /22 each).
func scanTargets() []*net.IPNet {
	var out []*net.IPNet
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, ad := range addrs {
			ipn, ok := ad.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || !ipn.IP.IsPrivate() {
				continue
			}
			ones, _ := ipn.Mask.Size()
			if ones < 22 {
				ones = 24 // a huge network: scan the /24 around us
			}
			mask := net.CIDRMask(ones, 32)
			out = append(out, &net.IPNet{IP: ipn.IP.To4().Mask(mask), Mask: mask})
		}
	}
	return out
}

func hostsIn(n *net.IPNet) []string {
	ones, _ := n.Mask.Size()
	base := binary.BigEndian.Uint32(n.IP.To4())
	count := uint32(1) << (32 - ones)
	var out []string
	for i := uint32(1); i+1 < count; i++ {
		b := make(net.IP, 4)
		binary.BigEndian.PutUint32(b, base+i)
		out = append(out, b.String())
	}
	return out
}

func inTargets(ip string, nets []*net.IPNet) bool {
	p := net.ParseIP(ip)
	for _, n := range nets {
		if n.Contains(p) {
			return true
		}
	}
	return false
}

// scanNetwork finds powered-on machines on the local networks (excluding this one).
func scanNetwork(ctx context.Context) map[string]*scanHost {
	nets := scanTargets()
	self := map[string]bool{}
	for _, ip := range localIPs() {
		self[ip] = true
	}
	var mu sync.Mutex
	found := map[string]*scanHost{}
	mark := func(ip string, port int, open bool) {
		mu.Lock()
		defer mu.Unlock()
		h := found[ip]
		if h == nil {
			h = &scanHost{IP: ip}
			found[ip] = h
		}
		if open {
			h.Ports = append(h.Ports, port)
		}
	}
	sem := make(chan struct{}, 256)
	var wg sync.WaitGroup
	d := net.Dialer{Timeout: 400 * time.Millisecond}
	for _, n := range nets {
		for _, ip := range hostsIn(n) {
			if self[ip] {
				continue
			}
			for _, port := range probePorts() {
				wg.Add(1)
				go func(ip string, port int) {
					defer wg.Done()
					select {
					case sem <- struct{}{}:
					case <-ctx.Done():
						return
					}
					defer func() { <-sem }()
					c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, fmt.Sprint(port)))
					if err == nil {
						c.Close()
						mark(ip, port, true)
					} else if strings.Contains(err.Error(), "refused") {
						mark(ip, port, false) // something is there, the port is just closed
					}
				}(ip, port)
			}
		}
	}
	wg.Wait()
	for ip, mac := range arpTable() {
		if self[ip] || !inTargets(ip, nets) {
			continue
		}
		h := found[ip]
		if h == nil {
			h = &scanHost{IP: ip}
			found[ip] = h
		}
		h.MAC = mac
	}
	// Names
	var nwg sync.WaitGroup
	nsem := make(chan struct{}, 48)
	for _, h := range found {
		sort.Ints(h.Ports)
		nwg.Add(1)
		go func(h *scanHost) {
			defer nwg.Done()
			nsem <- struct{}{}
			defer func() { <-nsem }()
			if n := netbiosName(h.IP); n != "" {
				h.Name, h.NetBIOS = n, true
				return
			}
			if n := mdnsName(h.IP); n != "" {
				h.Name, h.MDNS = n, true
				return
			}
			lctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
			defer cancel()
			if names, err := net.DefaultResolver.LookupAddr(lctx, h.IP); err == nil && len(names) > 0 {
				h.Name = strings.TrimSuffix(names[0], ".")
			}
		}(h)
	}
	nwg.Wait()
	return found
}

// ---------- ARP ----------

func validMAC(m string) bool {
	m = strings.ToLower(strings.ReplaceAll(m, "-", ":"))
	if len(m) < 11 || m == "ff:ff:ff:ff:ff:ff" || m == "00:00:00:00:00:00" || strings.HasPrefix(m, "01:00:5e") || strings.HasPrefix(m, "33:33") {
		return false
	}
	return strings.Count(m, ":") == 5
}

// parseARP reads the output of "arp -a" (Windows), "arp -an" (Mac) or /proc/net/arp (Linux).
func parseARP(out string) map[string]string {
	res := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(strings.NewReplacer("(", " ", ")", " ").Replace(sc.Text()))
		var ip, mac string
		for _, x := range f {
			if p := net.ParseIP(x); p != nil && p.To4() != nil && ip == "" {
				ip = x
			} else if validMAC(x) && mac == "" {
				mac = strings.ToLower(strings.ReplaceAll(x, "-", ":"))
			}
		}
		if ip == "" || mac == "" {
			continue
		}
		last := net.ParseIP(ip).To4()[3]
		if last == 255 || net.ParseIP(ip).IsMulticast() {
			continue
		}
		res[ip] = mac
	}
	return res
}

func arpTable() map[string]string {
	switch runtime.GOOS {
	case "linux":
		b, _ := os.ReadFile("/proc/net/arp")
		return parseARP(string(b))
	case "windows":
		out, _ := hidden(exec.Command("arp", "-a")).Output()
		return parseARP(string(out))
	default:
		out, _ := exec.Command("arp", "-an").Output()
		return parseARP(string(out))
	}
}

// ---------- NetBIOS (Windows computer names) ----------

func netbiosQuery() []byte {
	q := make([]byte, 0, 50)
	id := uint16(rand.Intn(65535))
	q = append(q, byte(id>>8), byte(id), 0, 0, 0, 1, 0, 0, 0, 0, 0, 0)
	name := make([]byte, 16)
	name[0] = '*'
	q = append(q, 32)
	for _, c := range name {
		q = append(q, 'A'+c>>4, 'A'+c&0x0F)
	}
	return append(q, 0, 0, 0x21, 0, 1) // NBSTAT, IN
}

// parseNetbios picks the computer name out of a node-status reply.
func parseNetbios(b []byte) string {
	if len(b) < 12+2 {
		return ""
	}
	i := 12
	if b[i]&0xC0 == 0xC0 {
		i += 2
	} else {
		for i < len(b) && b[i] != 0 {
			i += int(b[i]) + 1
		}
		i++
	}
	i += 10 // type, class, TTL, length
	if i >= len(b) {
		return ""
	}
	n := int(b[i])
	i++
	for k := 0; k < n && i+18 <= len(b); k++ {
		name := strings.TrimRight(string(b[i:i+15]), " \x00")
		suffix, flags := b[i+15], binary.BigEndian.Uint16(b[i+16:i+18])
		if suffix == 0 && flags&0x8000 == 0 && name != "" {
			return name
		}
		i += 18
	}
	return ""
}

func netbiosName(ip string) string {
	c, err := net.DialTimeout("udp", net.JoinHostPort(ip, "137"), time.Second)
	if err != nil {
		return ""
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(600 * time.Millisecond))
	if _, err := c.Write(netbiosQuery()); err != nil {
		return ""
	}
	buf := make([]byte, 1500)
	n, err := c.Read(buf)
	if err != nil {
		return ""
	}
	return parseNetbios(buf[:n])
}

// ---------- mDNS (Mac names like "Vatsals-MacBook-Pro.local") ----------

func reverseName(ip string) string {
	p := net.ParseIP(ip).To4()
	return fmt.Sprintf("%d.%d.%d.%d.in-addr.arpa", p[3], p[2], p[1], p[0])
}

func dnsQuery(name string, qtype uint16) []byte {
	q := []byte{byte(rand.Intn(256)), byte(rand.Intn(256)), 0, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, label := range strings.Split(name, ".") {
		q = append(q, byte(len(label)))
		q = append(q, label...)
	}
	return append(q, 0, byte(qtype>>8), byte(qtype), 0, 1)
}

// readName decodes a DNS name at off, following compression pointers.
func readName(b []byte, off int) (string, int) {
	var labels []string
	end := -1
	for jumps := 0; off < len(b) && jumps < 20; {
		l := int(b[off])
		switch {
		case l == 0:
			if end < 0 {
				end = off + 1
			}
			return strings.Join(labels, "."), end
		case l&0xC0 == 0xC0:
			if off+1 >= len(b) {
				return "", -1
			}
			if end < 0 {
				end = off + 2
			}
			off = int(binary.BigEndian.Uint16(b[off:off+2]) & 0x3FFF)
			jumps++
		default:
			if off+1+l > len(b) {
				return "", -1
			}
			labels = append(labels, string(b[off+1:off+1+l]))
			off += 1 + l
		}
	}
	return "", -1
}

// parsePTR returns the first PTR answer in a DNS reply.
func parsePTR(b []byte) string {
	if len(b) < 12 {
		return ""
	}
	qd, an := int(binary.BigEndian.Uint16(b[4:6])), int(binary.BigEndian.Uint16(b[6:8]))
	off := 12
	for i := 0; i < qd; i++ {
		_, off = readName(b, off)
		if off < 0 {
			return ""
		}
		off += 4
	}
	for i := 0; i < an && off >= 0 && off+10 <= len(b); i++ {
		_, off = readName(b, off)
		if off < 0 || off+10 > len(b) {
			return ""
		}
		typ := binary.BigEndian.Uint16(b[off : off+2])
		rdlen := int(binary.BigEndian.Uint16(b[off+8 : off+10]))
		off += 10
		if typ == 12 {
			name, _ := readName(b, off)
			return name
		}
		off += rdlen
	}
	return ""
}

func mdnsName(ip string) string {
	c, err := net.DialTimeout("udp", net.JoinHostPort(ip, "5353"), time.Second)
	if err != nil {
		return ""
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(700 * time.Millisecond))
	if _, err := c.Write(dnsQuery(reverseName(ip), 12)); err != nil {
		return ""
	}
	buf := make([]byte, 1500)
	n, err := c.Read(buf)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(parsePTR(buf[:n]), ".")
}

// guessKind labels a machine for the admin list.
func guessKind(h *scanHost, osName string) string {
	switch osName {
	case "windows":
		return "windows"
	case "darwin":
		return "mac"
	case "linux":
		return "other"
	}
	if h == nil {
		return "other"
	}
	has := map[int]bool{}
	for _, p := range h.Ports {
		has[p] = true
	}
	name := strings.ToLower(h.Name)
	switch {
	case has[62078] || strings.Contains(name, "iphone") || strings.Contains(name, "ipad") || strings.Contains(name, "android"):
		return "phone"
	case has[548] || strings.Contains(name, "macbook") || strings.Contains(name, "imac") || strings.Contains(name, "mac-mini") || strings.Contains(name, "macmini"):
		return "mac"
	case has[135] || h.NetBIOS:
		return "windows"
	case has[139] || has[445]:
		return "windows"
	case h.MDNS && !has[80]:
		return "mac"
	}
	return "other"
}
