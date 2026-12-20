package prober

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/miekg/dns"

	"mosdns-router/internal/echconfig"
)

// ECHConfigResolver obtains the ECHConfigList for one exact probe hostname.
// The returned bytes are the HTTPS RR's ech SvcParamValue, including its
// two-byte list-length prefix.
type ECHConfigResolver func(context.Context, string) ([]byte, error)

// NewDNSHTTPSResolver returns a resolver that obtains ECH from the HTTPS RR
// served by the supplied DNS endpoint. It deliberately does not fall back to
// A/AAAA lookup or ordinary TLS: absence of a valid ECH parameter is a refusal.
func NewDNSHTTPSResolver(address string) ECHConfigResolver {
	return func(ctx context.Context, hostname string) ([]byte, error) {
		if strings.TrimSpace(address) == "" {
			return nil, fmt.Errorf("ECH DNS resolver address is empty")
		}
		if strings.TrimSpace(hostname) == "" || strings.ContainsAny(hostname, "/:@") {
			return nil, fmt.Errorf("invalid ECH probe hostname %q", hostname)
		}
		query := new(dns.Msg)
		query.SetQuestion(dns.Fqdn(hostname), dns.TypeHTTPS)
		query.RecursionDesired = true
		opt := new(dns.OPT)
		opt.Hdr.Name = "."
		opt.Hdr.Rrtype = dns.TypeOPT
		opt.SetUDPSize(4096)
		query.Extra = append(query.Extra, opt)

		client := &dns.Client{Net: "tcp", Timeout: 3 * time.Second}
		response, _, err := client.ExchangeContext(ctx, query, address)
		if err != nil {
			return nil, fmt.Errorf("%s: query HTTPS record for ECH: %w", hostname, err)
		}
		if response == nil || !response.Response || response.Rcode != dns.RcodeSuccess {
			if response == nil {
				return nil, fmt.Errorf("%s: DNS resolver returned no response for ECH query", hostname)
			}
			return nil, fmt.Errorf("%s: DNS resolver answered %s for ECH query", hostname, dns.RcodeToString[response.Rcode])
		}

		var records []*dns.HTTPS
		for _, rr := range response.Answer {
			record, ok := rr.(*dns.HTTPS)
			if !ok {
				continue
			}
			if !strings.EqualFold(record.Hdr.Name, dns.Fqdn(hostname)) || record.Hdr.Class != dns.ClassINET {
				return nil, fmt.Errorf("%s: HTTPS answer contains an unexpected owner or class", hostname)
			}
			records = append(records, record)
		}
		if len(records) != 1 {
			return nil, fmt.Errorf("%s: HTTPS answer contains %d records, want exactly one for ECH", hostname, len(records))
		}
		if records[0].Priority == 0 {
			return nil, fmt.Errorf("%s: HTTPS alias record cannot directly supply ECH", hostname)
		}
		var raw []byte
		for _, value := range records[0].Value {
			ech, ok := value.(*dns.SVCBECHConfig)
			if !ok {
				continue
			}
			if raw != nil {
				return nil, fmt.Errorf("%s: HTTPS answer contains duplicate ech parameters", hostname)
			}
			parsed, err := echconfig.Parse(ech.ECH)
			if err != nil {
				return nil, fmt.Errorf("%s: invalid ECHConfigList: %w", hostname, err)
			}
			raw = parsed.Raw
		}
		if len(raw) == 0 {
			return nil, fmt.Errorf("%s: HTTPS record has no usable ech parameter", hostname)
		}
		return append([]byte(nil), raw...), nil
	}
}
