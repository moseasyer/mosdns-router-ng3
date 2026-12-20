package prober

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"mosdns-router/internal/candidate"
)

func serveECHTestDNS(t *testing.T, answer func(*dns.Msg, *dns.Msg)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &dns.Server{
		Listener: listener,
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, request *dns.Msg) {
			response := new(dns.Msg)
			response.SetReply(request)
			answer(request, response)
			_ = w.WriteMsg(response)
		}),
	}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() { _ = server.Shutdown() })
	return listener.Addr().String()
}

func TestDNSHTTPSResolverRefusesHTTPSRecordWithoutECH(t *testing.T) {
	address := serveECHTestDNS(t, func(request, response *dns.Msg) {
		response.Answer = append(response.Answer, &dns.HTTPS{
			SVCB: dns.SVCB{
				Hdr:      dns.RR_Header{Name: request.Question[0].Name, Rrtype: dns.TypeHTTPS, Class: dns.ClassINET, Ttl: 60},
				Priority: 1,
				Target:   ".",
			},
		})
	})
	_, err := NewDNSHTTPSResolver(address)(context.Background(), "probe.example")
	if err == nil || !strings.Contains(err.Error(), "no usable ech") {
		t.Fatalf("resolver error = %v, want missing-ECH refusal", err)
	}
}

func TestDNSHTTPSResolverRefusesMalformedECH(t *testing.T) {
	address := serveECHTestDNS(t, func(request, response *dns.Msg) {
		response.Answer = append(response.Answer, &dns.HTTPS{
			SVCB: dns.SVCB{
				Hdr:      dns.RR_Header{Name: request.Question[0].Name, Rrtype: dns.TypeHTTPS, Class: dns.ClassINET, Ttl: 60},
				Priority: 1,
				Target:   ".",
				Value:    []dns.SVCBKeyValue{&dns.SVCBECHConfig{ECH: []byte{0, 1}}},
			},
		})
	})
	_, err := NewDNSHTTPSResolver(address)(context.Background(), "probe.example")
	if err == nil || !strings.Contains(err.Error(), "invalid ECHConfigList") {
		t.Fatalf("resolver error = %v, want malformed-ECH refusal", err)
	}
}

func TestCloudflareProbeWithoutECHResolverNeverDials(t *testing.T) {
	var dials atomic.Int64
	measure := New(Options{
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			return nil, errors.New("dial must not happen")
		},
	})
	subject := candidate.Candidate{
		Provider: candidate.ProviderCloudflare,
		IP:       netip.MustParseAddr("1.1.1.1"),
		Source:   candidate.SourceCloudflare,
	}
	profile := candidate.ProbeProfile{Hostname: "probe.example", URL: "https://probe.example/cdn-cgi/trace", Port: 443}
	dialTLS := measure.dialTLSFor(subject, profile, &probeTimings{})
	_, err := dialTLS(context.Background(), "tcp", "probe.example:443")
	if err == nil || !strings.Contains(err.Error(), "requires ECH") {
		t.Fatalf("dialTLS error = %v, want missing-resolver refusal", err)
	}
	if got := dials.Load(); got != 0 {
		t.Fatalf("dialer called %d times, want zero", got)
	}
}

func TestCloudFrontProbeDoesNotRequireECHResolver(t *testing.T) {
	var dials atomic.Int64
	measure := New(Options{
		TLSHandshakeTimeout: time.Second,
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			return nil, errors.New("test dial reached")
		},
	})
	subject := candidate.Candidate{
		Provider: candidate.ProviderCloudFront,
		IP:       netip.MustParseAddr("1.1.1.1"),
		Source:   candidate.SourceCloudFront,
		Hostname: "probe.example",
	}
	profile := candidate.ProbeProfile{Hostname: "probe.example", URL: "https://probe.example/", Port: 443}
	dialTLS := measure.dialTLSFor(subject, profile, &probeTimings{})
	_, err := dialTLS(context.Background(), "tcp", "probe.example:443")
	if err == nil || !strings.Contains(err.Error(), "test dial reached") {
		t.Fatalf("dialTLS error = %v, want ordinary CloudFront dial error", err)
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("dialer called %d times, want one", got)
	}
}
