package egress

import (
	"encoding/binary"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/cubeplexai/cubepod/api/v1alpha1"
)

func TestListenDNSPacketConns_WildcardBindsLoopback(t *testing.T) {
	pcs, err := listenDNSPacketConns(":0")
	if err != nil {
		t.Fatalf("listenDNSPacketConns(:0) error: %v", err)
	}
	defer func() {
		for _, pc := range pcs {
			_ = pc.Close()
		}
	}()

	if len(pcs) == 0 {
		t.Fatal("expected at least one loopback PacketConn")
	}

	var sawIPv4Loopback bool
	for _, pc := range pcs {
		ua, ok := pc.LocalAddr().(*net.UDPAddr)
		if !ok {
			t.Fatalf("unexpected LocalAddr type %T", pc.LocalAddr())
		}
		if ua.IP.IsUnspecified() {
			t.Fatalf("expected explicit loopback bind, got unspecified %v", ua.IP)
		}
		if !ua.IP.IsLoopback() {
			t.Fatalf("expected loopback bind, got %v", ua.IP)
		}
		if ua.IP.Equal(net.IPv4(127, 0, 0, 1)) {
			sawIPv4Loopback = true
		}
	}
	if !sawIPv4Loopback {
		t.Fatal("expected 127.0.0.1 loopback listener")
	}
}

func TestListenDNSPacketConns_IPv4WildcardBindsLoopback(t *testing.T) {
	pcs, err := listenDNSPacketConns("0.0.0.0:0")
	if err != nil {
		t.Fatalf("listenDNSPacketConns(0.0.0.0:0) error: %v", err)
	}
	defer func() {
		for _, pc := range pcs {
			_ = pc.Close()
		}
	}()

	if len(pcs) != 1 {
		t.Fatalf("expected 1 PacketConn, got %d", len(pcs))
	}
	ua := pcs[0].LocalAddr().(*net.UDPAddr)
	if !ua.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("expected 127.0.0.1, got %v", ua.IP)
	}
}

func TestListenDNSPacketConns_ConnectedUDPReplyFromLoopback(t *testing.T) {
	pcs, err := listenDNSPacketConns("0.0.0.0:0")
	if err != nil {
		t.Fatalf("listenDNSPacketConns error: %v", err)
	}
	defer func() {
		for _, pc := range pcs {
			_ = pc.Close()
		}
	}()

	srv := NewDNSServer(DNSConfig{
		GetPolicy: func() v1alpha1.NetworkPolicySpec {
			return v1alpha1.NetworkPolicySpec{DefaultAction: v1alpha1.NetworkDefaultDeny}
		},
		Metrics: NewMetrics(),
	})
	go func() {
		_ = srv.ServePacketConn(pcs[0])
	}()

	conn, err := net.DialTimeout("udp4", pcs[0].LocalAddr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial connected udp4: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	query := buildTestDNSQuery(0x1234, "example.com")
	if _, err := conn.Write(query); err != nil {
		t.Fatalf("write query: %v", err)
	}
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("connected udp4 read failed: %v", err)
	}
	if n < dnsHeaderLen {
		t.Fatalf("short DNS response: %d bytes", n)
	}
	if gotID := binary.BigEndian.Uint16(buf[0:2]); gotID != 0x1234 {
		t.Fatalf("unexpected txid: 0x%x", gotID)
	}
	if rcode := buf[3] & 0x0f; rcode != dnsRcodeRefused {
		t.Fatalf("expected RCODE=%d (Refused), got %d", dnsRcodeRefused, rcode)
	}
}

func buildTestDNSQuery(txid uint16, name string) []byte {
	msg := make([]byte, dnsHeaderLen)
	binary.BigEndian.PutUint16(msg[0:2], txid)
	binary.BigEndian.PutUint16(msg[2:4], 0x0100) // RD=1
	binary.BigEndian.PutUint16(msg[4:6], 1)      // QDCOUNT=1
	for _, label := range strings.Split(name, ".") {
		msg = append(msg, byte(len(label)))
		msg = append(msg, label...)
	}
	msg = append(msg, 0x00, 0x00, 0x01, 0x00, 0x01) // QTYPE=A, QCLASS=IN
	return msg
}
