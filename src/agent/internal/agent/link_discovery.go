package agent

import (
	"net"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
)

// Publish only on the Wi-Fi interface while authenticated LAN access is
// enabled. DNS-SD names identify candidates, never credentials or trust.
func (s *Server) advertiseLink() {
	for !s.closing.Load() && s.httpsServing.Load() {
		ip := wifiIP()
		available := ip != nil && s.lanAccess.Enabled() && s.lanAccess.PasswordSet()
		s.link().expire(available)
		if available {
			if iface, err := net.InterfaceByName("wlan0"); err == nil {
				s.announceOn(iface, ip)
			}
		}
		time.Sleep(2 * time.Second)
	}
}

func linkRecords(id string, ip net.IP, port int, ttl uint32) []dnsmessage.Resource {
	service := dnsmessage.MustNewName("_aico-link._tcp.local.")
	instance := dnsmessage.MustNewName("Aico-" + id + "." + service.String())
	host := dnsmessage.MustNewName("aico-" + id + ".local.")
	shared := dnsmessage.ResourceHeader{Name: service, Class: dnsmessage.ClassINET, TTL: ttl}
	unique := dnsmessage.ResourceHeader{Name: instance, Class: dnsmessage.ClassINET | 0x8000, TTL: ttl}
	address := unique
	address.Name = host
	return []dnsmessage.Resource{
		{Header: shared, Body: &dnsmessage.PTRResource{PTR: instance}},
		{Header: unique, Body: &dnsmessage.SRVResource{Port: uint16(port), Target: host}},
		{Header: unique, Body: &dnsmessage.TXTResource{TXT: []string{"v=1"}}},
		{Header: address, Body: &dnsmessage.AResource{A: [4]byte(ip.To4())}},
	}
}

func (s *Server) announceOn(iface *net.Interface, ip net.IP) {
	group := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	conn, err := net.ListenMulticastUDP("udp4", iface, group)
	if err != nil {
		return
	}
	defer conn.Close()
	multicast := ipv4.NewPacketConn(conn)
	if multicast.SetMulticastInterface(iface) != nil || multicast.SetMulticastTTL(255) != nil {
		return
	}
	id := s.httpsAuthority.DiscoveryID()
	records := linkRecords(id, ip, s.HTTPSPort(), 60)
	send := func() {
		msg := dnsmessage.Message{Header: dnsmessage.Header{Response: true, Authoritative: true}, Answers: records}
		packet, _ := msg.Pack()
		_, _ = conn.WriteToUDP(packet, group)
	}
	var buf [4096]byte
	var last, check time.Time
	for !s.closing.Load() && s.httpsServing.Load() {
		if time.Since(check) > 2*time.Second {
			available := ip.Equal(wifiIP()) && s.lanAccess.Enabled() && s.lanAccess.PasswordSet()
			s.link().expire(available)
			if !available {
				break
			}
			check = time.Now()
		}
		if time.Since(last) > 30*time.Second {
			send()
			last = time.Now()
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, _, err := conn.ReadFromUDP(buf[:])
		if err != nil {
			if e, ok := err.(net.Error); ok && e.Timeout() {
				continue
			}
			return
		}
		if time.Since(last) < 100*time.Millisecond {
			continue
		}
		var parser dnsmessage.Parser
		h, err := parser.Start(buf[:n])
		if err != nil || h.Response {
			continue
		}
		for {
			q, err := parser.Question()
			if err != nil {
				break
			}
			if strings.EqualFold(q.Name.String(), records[0].Header.Name.String()) || strings.EqualFold(q.Name.String(), records[1].Header.Name.String()) || strings.EqualFold(q.Name.String(), records[3].Header.Name.String()) {
				send()
				last = time.Now()
				break
			}
		}
	}
	for i := range records {
		records[i].Header.TTL = 0
	}
	send()
}
