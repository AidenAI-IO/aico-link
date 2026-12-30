package agent

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
)

const adbConnectService = "_adb-tls-connect._tcp.local."

var errADBDiscovery = errors.New("ADB connection service not found")

// The Wi-Fi HTTPS peer is the only permitted target. DNS-SD supplies a port,
// never a host or a replacement for ADB authentication. Android includes the
// SRV record in the additional section of its PTR response.
func adbConnectPort(packet []byte, peer *net.UDPAddr, phone net.IP) string {
	if peer.Port != 5353 || !phone.Equal(peer.IP) {
		return ""
	}
	var msg dnsmessage.Message
	if msg.Unpack(packet) != nil || !msg.Response || msg.RCode != dnsmessage.RCodeSuccess {
		return ""
	}
	for _, rr := range append(msg.Answers, msg.Additionals...) {
		srv, ok := rr.Body.(*dnsmessage.SRVResource)
		if !ok || srv.Port == 0 || rr.Header.TTL == 0 || rr.Header.Class&0x7fff != dnsmessage.ClassINET {
			continue
		}
		name := strings.ToLower(rr.Header.Name.String())
		if strings.HasSuffix(name, "."+adbConnectService) {
			return strconv.Itoa(int(srv.Port))
		}
	}
	return ""
}

// Some Debian adb builds accept "mdns services" but return no records.
// Query the Android connect service on the same WLAN as the requesting app.
func discoverADBPort(ctx context.Context, phone net.IP) (string, error) {
	iface, err := net.InterfaceByName("wlan0")
	if err != nil {
		return "", errADBDiscovery
	}
	group := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	conn, err := net.ListenMulticastUDP("udp4", iface, group)
	if err != nil {
		return "", errADBDiscovery
	}
	defer conn.Close()
	multicast := ipv4.NewPacketConn(conn)
	if multicast.SetMulticastInterface(iface) != nil || multicast.SetMulticastTTL(255) != nil {
		return "", errADBDiscovery
	}
	query := dnsmessage.Message{Questions: []dnsmessage.Question{{
		Name: dnsmessage.MustNewName(adbConnectService), Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET,
	}}}
	packet, err := query.Pack()
	if err != nil {
		return "", errADBDiscovery
	}
	var buf [4096]byte
	for _, wait := range []time.Duration{600 * time.Millisecond, time.Second, 1500 * time.Millisecond} {
		if ctx.Err() != nil || conn.SetDeadline(time.Now().Add(wait)) != nil {
			break
		}
		if _, err := conn.WriteToUDP(packet, group); err != nil {
			break
		}
		for ctx.Err() == nil {
			n, peer, err := conn.ReadFromUDP(buf[:])
			if err != nil {
				break
			}
			if port := adbConnectPort(buf[:n], peer, phone); port != "" {
				return port, nil
			}
		}
	}
	return "", errADBDiscovery
}
