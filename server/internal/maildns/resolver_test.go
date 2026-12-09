package maildns

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// testDNSAddr is the address of the test DNS server.
const testDNSAddr = "127.0.0.1:24185"

// serveDNS answers on UDP and TCP from answer: it gets the question and the transport ("udp" or "tcp").
func serveDNS(t *testing.T, answer func(q dnsmessage.Question, transport string) (dnsmessage.RCode, []dnsmessage.Resource, bool)) {
	t.Helper()
	reply := func(packet []byte, transport string) []byte {
		var query dnsmessage.Message
		if err := query.Unpack(packet); err != nil || len(query.Questions) != 1 {
			return nil
		}
		q := query.Questions[0]
		rcode, answers, truncated := answer(q, transport)
		msg := dnsmessage.Message{Header: dnsmessage.Header{ID: query.ID, Response: true, RCode: rcode,
			Truncated: truncated}, Questions: []dnsmessage.Question{q}}
		for _, a := range answers {
			a.Header.Name, a.Header.Class = q.Name, dnsmessage.ClassINET
			msg.Answers = append(msg.Answers, a)
		}
		out, err := msg.Pack()
		if err != nil {
			t.Error(err)
		}
		return out
	}
	udp, err := net.ListenPacket("udp", testDNSAddr)
	if err != nil {
		t.Fatal(err)
	}
	tcp, err := net.Listen("tcp", testDNSAddr)
	if err != nil {
		udp.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { udp.Close(); tcp.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			if out := reply(buf[:n], "udp"); out != nil {
				udp.WriteTo(out, from)
			}
		}
	}()
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				var size [2]byte
				if _, err := io.ReadFull(conn, size[:]); err != nil {
					return
				}
				body := make([]byte, binary.BigEndian.Uint16(size[:]))
				if _, err := io.ReadFull(conn, body); err != nil {
					return
				}
				out := reply(body, "tcp")
				conn.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(out))), out...))
			}()
		}
	}()
}

func TestResolverAnswersAndErrors(t *testing.T) {
	txt := func(parts ...string) dnsmessage.Resource {
		return dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Type: dnsmessage.TypeTXT},
			Body: &dnsmessage.TXTResource{TXT: parts}}
	}
	serveDNS(t, func(q dnsmessage.Question, transport string) (dnsmessage.RCode, []dnsmessage.Resource, bool) {
		switch q.Name.String() {
		case "_orbit-verify.example.com.":
			return dnsmessage.RCodeSuccess, []dnsmessage.Resource{txt("orbit-verify=", "tok")}, false
		case "big.example.com.":
			if transport == "udp" {
				return dnsmessage.RCodeSuccess, nil, true
			}
			return dnsmessage.RCodeSuccess, []dnsmessage.Resource{txt("over tcp")}, false
		case "example.com.":
			if q.Type == dnsmessage.TypeMX {
				return dnsmessage.RCodeSuccess, []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Type: dnsmessage.TypeMX},
					Body:   &dnsmessage.MXResource{Pref: 10, MX: dnsmessage.MustNewName("MX.Orbit.Test.")}}}, false
			}
			return dnsmessage.RCodeSuccess, nil, false // no records of this type
		case "1.2.0.192.in-addr.arpa.":
			return dnsmessage.RCodeSuccess, []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Type: dnsmessage.TypePTR},
				Body:   &dnsmessage.PTRResource{PTR: dnsmessage.MustNewName("Host.Example.")}}}, false
		case "broken.example.com.":
			return dnsmessage.RCodeServerFailure, nil, false
		}
		return dnsmessage.RCodeNameError, nil, false
	})
	ctx := context.Background()
	dns := NewHickoryDns(netip.MustParseAddrPort(testDNSAddr))

	if got, err := dns.Txt(ctx, "_orbit-verify.example.com"); err != nil || !slices.Equal(got, []string{"orbit-verify=tok"}) {
		t.Fatalf("txt: %q %v", got, err)
	}
	if got, err := dns.Txt(ctx, "big.example.com."); err != nil || !slices.Equal(got, []string{"over tcp"}) {
		t.Fatalf("tcp fallback: %q %v", got, err)
	}
	if got, err := dns.Mx(ctx, "example.com"); err != nil || !slices.Equal(got, []Mx{{10, "mx.orbit.test"}}) {
		t.Fatalf("mx: %v %v", got, err)
	}
	if got, err := dns.Ptr(ctx, netip.MustParseAddr("192.0.2.1")); err != nil || !slices.Equal(got, []string{"host.example"}) {
		t.Fatalf("ptr: %q %v", got, err)
	}
	if _, err := dns.Txt(ctx, "example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no data: %v", err)
	}
	if _, err := dns.Txt(ctx, "missing.example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nxdomain: %v", err)
	}
	var other *OtherError
	if _, err := dns.Txt(ctx, "broken.example.com"); !errors.As(err, &other) {
		t.Fatalf("servfail: %v", err)
	}
	if _, err := dns.Txt(ctx, "a..example.com"); !errors.As(err, &other) {
		t.Fatalf("bad name: %v", err)
	}
	if zone := dns.AtServers(nil); zone != nil {
		t.Fatal("no servers, no zone lookup")
	}
}
