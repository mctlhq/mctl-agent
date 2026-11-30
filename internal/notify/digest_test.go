package notify

import (
	"errors"
	"testing"
	"time"

	"github.com/mctlhq/mctl-agent/internal/ticket"
)

// The whole message is pinned for a fixed asOf: dropping the header timestamp
// or a window anchor fails this test. asOf is given in a non-UTC zone to pin
// the conversion too.
func TestSendDailyDigestRendersAsOfAndSource(t *testing.T) {
	asOf := time.Date(2026, 11, 15, 11, 0, 0, 0, time.FixedZone("UTC+2", 2*60*60))
	resolved, prs := 3, 0

	for _, tc := range []struct {
		name     string
		source   DigestSource
		open     []*ticket.Ticket
		resolved *int
		prs      *int
		want     string
	}{
		{
			name:     "scheduled, all clear",
			source:   DigestScheduled,
			resolved: &resolved,
			prs:      &prs,
			want: "<b>Daily Digest — 2026-11-15 09:00 UTC</b> (scheduled)\n\n" +
				"Open incidents: <b>0</b>\n" +
				"Resolved (since 2026-11-14 09:00 UTC): <b>3</b>\n" +
				"PRs merged (since 2026-11-14 09:00 UTC): <b>0</b>\n" +
				"\nAll clear — no open incidents.",
		},
		{
			name:   "on demand, counters unreadable",
			source: DigestOnDemand,
			open:   []*ticket.Ticket{heldTicket()},
			want: "<b>Daily Digest — 2026-11-15 09:00 UTC</b> (on demand)\n\n" +
				"Open incidents: <b>1</b>\n" +
				"Resolved (since 2026-11-14 09:00 UTC): <b>unknown</b>\n" +
				"PRs merged (since 2026-11-14 09:00 UTC): <b>unknown</b>\n" +
				"\n<b>Active:</b>\n" +
				"🟡 <code>abcdef12</code> labs/mctl-alice — generic\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg, sent := recordingTelegram(t)
			if err := tg.SendDailyDigest(asOf, tc.source, tc.open, tc.resolved, tc.prs); err != nil {
				t.Fatal(err)
			}
			got := sent()
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("digest = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDigestCount(t *testing.T) {
	if got := DigestCount(0, nil); got == nil || *got != 0 {
		t.Errorf("an observed zero should stay 0, got %v", got)
	}
	if got := DigestCount(0, errors.New("read failed")); got != nil {
		t.Errorf("a failed read should be unknown, got %d", *got)
	}
}
