// Copyright 2025 MCTL Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mctlhq/mctl-agent/internal/notify"
	"github.com/mctlhq/mctl-agent/internal/ticket"
)

// The 09:00 digest says when it was taken and that it was the scheduled one.
func TestSendDigestIsStampedScheduled(t *testing.T) {
	store, err := ticket.NewStore(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	sent := make(chan string, 1)
	bot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		sent <- msg.Text
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(bot.Close)

	sendDigest(context.Background(), store, notify.NewTelegram("token", "1", nil).WithAPIBase(bot.URL))

	want := regexp.MustCompile(`^<b>Daily Digest — \d{4}-\d{2}-\d{2} \d{2}:\d{2} UTC</b> \(scheduled\)\n`)
	select {
	case got := <-sent:
		if !want.MatchString(got) {
			t.Fatalf("digest %q, want header matching %s", got, want)
		}
	default:
		t.Fatal("no digest was sent")
	}
}

// captureWarnUnsetAuthTokens redirects the default slog logger to a buffer
// for the duration of the call, restoring the previous default on return, so
// tests can assert on emitted warnings without touching stdout.
func captureWarnUnsetAuthTokens(t *testing.T, agentAPIToken, alertWebhookToken, telegramWebhookSecret string) string {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))

	warnUnsetAuthTokens(agentAPIToken, alertWebhookToken, telegramWebhookSecret)

	return buf.String()
}

func TestWarnUnsetAuthTokensWarnsForEachUnsetVar(t *testing.T) {
	out := captureWarnUnsetAuthTokens(t, "", "", "")

	for _, want := range []string{"AGENT_API_TOKEN", "ALERTMANAGER_WEBHOOK_TOKEN", "TELEGRAM_WEBHOOK_SECRET"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected a warning naming %q, got:\n%s", want, out)
		}
	}
	if got := strings.Count(out, "level=WARN"); got != 3 {
		t.Errorf("expected 3 warnings (one per unset var), got %d:\n%s", got, out)
	}
}

func TestWarnUnsetAuthTokensSilentWhenAllSet(t *testing.T) {
	out := captureWarnUnsetAuthTokens(t, "api-token", "alert-token", "telegram-secret")

	if out != "" {
		t.Errorf("expected no warnings when all tokens are set, got:\n%s", out)
	}
}

func TestWarnUnsetAuthTokensWarnsOnlyForUnsetVars(t *testing.T) {
	out := captureWarnUnsetAuthTokens(t, "api-token", "", "telegram-secret")

	if strings.Contains(out, "AGENT_API_TOKEN") {
		t.Errorf("did not expect a warning for AGENT_API_TOKEN (it was set), got:\n%s", out)
	}
	if !strings.Contains(out, "ALERTMANAGER_WEBHOOK_TOKEN") {
		t.Errorf("expected a warning for ALERTMANAGER_WEBHOOK_TOKEN, got:\n%s", out)
	}
	if strings.Contains(out, "TELEGRAM_WEBHOOK_SECRET") {
		t.Errorf("did not expect a warning for TELEGRAM_WEBHOOK_SECRET (it was set), got:\n%s", out)
	}
}

func TestRedactDSNHidesPassword(t *testing.T) {
	const dsn = "postgresql://mctl-agent:s3cr3t@shared-pg-rw.platform-db.svc:5432/mctl-agent"

	got := redactDSN(dsn)

	if strings.Contains(got, "s3cr3t") {
		t.Fatalf("password leaked in redacted DSN: %q", got)
	}
	for _, want := range []string{"mctl-agent", "shared-pg-rw.platform-db.svc:5432"} {
		if !strings.Contains(got, want) {
			t.Errorf("redacted DSN lost %q: %q", want, got)
		}
	}
}

func TestRedactDSNLeavesSQLitePathAlone(t *testing.T) {
	const path = "/data/mctl-agent.db"

	if got := redactDSN(path); got != path {
		t.Errorf("redactDSN(%q) = %q, want unchanged", path, got)
	}
}

func TestIsTransientDialError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"connection refused", errors.New(`migrating: dial tcp 10.43.131.86:5432: connect: connection refused`), true},
		{"dns not ready", errors.New(`dial tcp: lookup shared-pg-rw: no such host`), true},
		{"net.OpError", &net.OpError{Op: "dial", Err: errors.New("boom")}, true},
		{"postgres still recovering", errors.New(`pq: the database system is starting up`), true},
		{"bad migration", errors.New(`migrating: syntax error at or near "CREAT"`), false},
		{"bad dsn", errors.New(`opening postgres: missing "=" after "postgres" in connection info string`), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isTransientDialError(tt.err); got != tt.want {
				t.Errorf("isTransientDialError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// A permanent error must not be retried: the pod should exit immediately
// instead of sitting out the whole init budget on an error that cannot heal.
func TestInitTicketStoreFailsFastOnPermanentError(t *testing.T) {
	start := time.Now()

	_, err := initTicketStore(context.Background(), "postgres://user@127.0.0.1:5432/db?sslmode=bogus-mode")

	if err == nil {
		t.Fatal("expected an error for an invalid DSN")
	}
	if elapsed := time.Since(start); elapsed > storeInitBudget {
		t.Errorf("permanent error was retried: took %s, budget is %s", elapsed, storeInitBudget)
	}
}

// A cancelled context (SIGTERM during startup) must stop the retry loop
// rather than hold the process for the remainder of the budget.
func TestInitTicketStoreStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()

	// Port 1 on loopback refuses connections, so this is the transient path
	// the retry loop is meant to cover.
	_, err := initTicketStore(ctx, "postgres://user:pass@127.0.0.1:1/db?sslmode=disable")

	if err == nil {
		t.Fatal("expected an error when the context is already cancelled")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error does not wrap context.Canceled: %v", err)
	}
	if elapsed := time.Since(start); elapsed > storeInitBudget {
		t.Errorf("cancellation ignored: took %s, budget is %s", elapsed, storeInitBudget)
	}
}

func TestWithConnectTimeout(t *testing.T) {
	t.Run("adds a bound to a postgres DSN", func(t *testing.T) {
		got := withConnectTimeout("postgresql://u:p@host:5432/db?sslmode=disable")

		if !strings.Contains(got, "connect_timeout=3") {
			t.Errorf("connect_timeout not applied: %q", got)
		}
		if !strings.Contains(got, "sslmode=disable") {
			t.Errorf("existing query params lost: %q", got)
		}
	})

	t.Run("keeps an operator-supplied value", func(t *testing.T) {
		const dsn = "postgres://u:p@host:5432/db?connect_timeout=30"

		if got := withConnectTimeout(dsn); got != dsn {
			t.Errorf("withConnectTimeout(%q) = %q, want unchanged", dsn, got)
		}
	})

	t.Run("leaves a SQLite path alone", func(t *testing.T) {
		const path = "/data/mctl-agent.db"

		if got := withConnectTimeout(path); got != path {
			t.Errorf("withConnectTimeout(%q) = %q, want unchanged", path, got)
		}
	})
}

func TestRedactDSNFailsClosedOnUnparseableInput(t *testing.T) {
	// A control character makes url.Parse fail; the raw string must not survive.
	got := redactDSN("postgres://u:hunter2@host\x7f:5432/db")

	if strings.Contains(got, "hunter2") {
		t.Fatalf("password survived an unparseable DSN: %q", got)
	}
}

// A transient error that never clears must consume the whole budget — the
// loop keeps retrying rather than giving up after the first refusal — and
// then report that error instead of hanging past the budget.
func TestInitTicketStoreRetriesForTheWholeBudget(t *testing.T) {
	// Bind a port, then close it, so dials to it are refused: the transient
	// branch the retry loop exists for.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil { // port is now closed → connection refused
		t.Fatalf("close: %v", err)
	}

	start := time.Now()
	_, err = initTicketStore(context.Background(), "postgres://u:p@"+addr+"/db?sslmode=disable")

	if err == nil {
		t.Fatal("expected the budget to be exhausted")
	}
	elapsed := time.Since(start)
	if elapsed < storeInitBudget {
		t.Errorf("gave up after %s without exhausting the %s budget", elapsed, storeInitBudget)
	}
	// connect_timeout bounds each dial, so overshoot stays within one attempt.
	if max := storeInitBudget + 5*time.Second; elapsed > max {
		t.Errorf("overran the budget: took %s, expected under %s", elapsed, max)
	}
}

// The behaviour the retry loop exists for: unreachable on the first attempt,
// reachable on the next, and the store is returned rather than the error.
func TestInitTicketStoreSucceedsAfterATransientFailure(t *testing.T) {
	original := newTicketStore
	t.Cleanup(func() { newTicketStore = original })

	attempts := 0
	newTicketStore = func(ctx context.Context, connStr string) (*ticket.Store, error) {
		attempts++
		if attempts == 1 {
			return nil, fmt.Errorf("migrating: dial tcp 10.43.131.86:5432: connect: connection refused")
		}
		// Attempt 2 lands after the pod network is up. A SQLite store stands
		// in for the real one — initTicketStore only cares that it opened.
		return ticket.NewStore(ctx, filepath.Join(t.TempDir(), "agent.db"))
	}

	store, err := initTicketStore(context.Background(), "postgres://u:p@host:5432/db")

	if err != nil {
		t.Fatalf("initTicketStore returned %v, want success on attempt 2", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if attempts != 2 {
		t.Errorf("attempts = %d, want 2", attempts)
	}
}

func TestRedactDSNHandlesKeyValueForm(t *testing.T) {
	tests := []struct {
		name string
		dsn  string
	}{
		{"bare value", "host=shared-pg-rw port=5432 user=mctl-agent password=s3cr3t dbname=mctl-agent"},
		{"quoted value", "host=shared-pg-rw user=mctl-agent password='s3cr3t with spaces' dbname=mctl-agent"},
		{"spaces around =", "host=shared-pg-rw password = s3cr3t dbname=mctl-agent"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := redactDSN(tt.dsn)

			if strings.Contains(got, "s3cr3t") {
				t.Errorf("password leaked: %q", got)
			}
			if !strings.Contains(got, "host=shared-pg-rw") {
				t.Errorf("redaction ate the rest of the DSN: %q", got)
			}
		})
	}
}

func TestRedactDSNHandlesPasswordQueryParameter(t *testing.T) {
	// A URI DSN may carry the password as a connection parameter instead of
	// in the userinfo, where the userinfo branch would never see it.
	got := redactDSN("postgres://mctl-agent@shared-pg-rw:5432/db?password=s3cr3t&sslmode=require")

	if strings.Contains(got, "s3cr3t") {
		t.Fatalf("password leaked from the query string: %q", got)
	}
	if !strings.Contains(got, "sslmode=require") {
		t.Errorf("unrelated parameters lost: %q", got)
	}
	if !strings.Contains(got, "mctl-agent") {
		t.Errorf("username lost: %q", got)
	}
}
