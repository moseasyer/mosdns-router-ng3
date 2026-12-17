package health

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"mosdns-router/internal/candidate"
)

func TestDecideVerdictRequiresRepresentativeAndAtLeastOneAlternative(t *testing.T) {
	subject := candidate.Candidate{
		Provider: candidate.ProviderCloudflare,
		IP:       netip.MustParseAddr("104.16.1.1"),
		Source:   candidate.SourceRetained,
	}
	refused := errors.New("alternative hostname refused")

	tests := []struct {
		name    string
		answers []proofAnswer
		want    Verdict
	}{
		{
			name: "one alternative passes",
			answers: []proofAnswer{
				{dispatched: true},
				{dispatched: true, err: refused},
				{dispatched: true},
			},
			want: VerdictHealthy,
		},
		{
			name: "all alternatives fail",
			answers: []proofAnswer{
				{dispatched: true},
				{dispatched: true, err: refused},
				{dispatched: true, err: refused},
			},
			want: VerdictFailed,
		},
		{
			name: "required representative fails",
			answers: []proofAnswer{
				{dispatched: true, err: refused},
				{dispatched: true},
			},
			want: VerdictFailed,
		},
		{
			name: "required representative was not attempted",
			answers: []proofAnswer{
				{},
				{dispatched: true},
			},
			want: VerdictUnknown,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, detail := decideVerdict(context.Background(), subject, test.answers, 1)
			if got != test.want {
				t.Fatalf("decideVerdict = %s (%s), want %s", got, detail, test.want)
			}
		})
	}
}
