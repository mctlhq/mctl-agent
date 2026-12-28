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

package monitor

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/mctlhq/mctl-agent/internal/mctlclient"
	"github.com/mctlhq/mctl-agent/internal/metrics"
	"github.com/mctlhq/mctl-agent/internal/ticket"
)

// Poller periodically checks service health via mctl-api.
type Poller struct {
	client   *mctlclient.Client
	store    *ticket.Store
	onTicket func(*ticket.Ticket)
	// StaleAfter enables auto-resolution of open tickets whose UpdatedAt
	// has not advanced within this window. Zero disables the GC pass.
	StaleAfter time.Duration
	// AnalyzingAfter enables auto-resolution of tickets stuck in StatusAnalyzing
	// beyond this window. Zero disables this GC pass.
	AnalyzingAfter time.Duration
	// EscalatedAfter enables auto-resolution of tickets stuck in StatusEscalated
	// (diagnosed, handed to a human, never acted on). Same contract as the
	// others: 0 disables it.
	EscalatedAfter time.Duration
	// FixProposedAfter enables auto-resolution of tickets stuck in StatusFixProposed
	// beyond this window. Zero disables this GC pass.
	FixProposedAfter time.Duration
	// OrphanAfter enables auto-resolution of open tickets whose (tenant, service)
	// is absent from the service inventory. Zero (or negative) disables this pass.
	OrphanAfter time.Duration
	// AMReconcileEnabled enables the AlertManager reconciliation pass.
	AMReconcileEnabled bool
	// AMReconcileMinAge is the minimum ticket age before AM reconcile
	// will auto-resolve it (prevents resolving during transient flap windows).
	AMReconcileMinAge time.Duration
	// AMClient is the AlertManager API client. Nil disables the pass.
	AMClient *AlertManagerClient
	// MaxAnalyzingAge is an absolute TTL for tickets stuck in StatusAnalyzing,
	// measured from CreatedAt. Unlike AnalyzingAfter (which uses UpdatedAt),
	// this cap is not reset by flapping alert heartbeats. Zero disables the cap.
	MaxAnalyzingAge time.Duration
	// RecoveredAfter enables closing the poller's own argocd_app_degraded
	// tickets once the poller observes the application Healthy and Synced:
	// the ticket is resolved when it has gone this long without a Degraded
	// observation (each one bumps UpdatedAt). Zero or negative disables the
	// pass. NewPoller sets DefaultRecoveredAfter.
	RecoveredAfter time.Duration
	// FlapCooldown suppresses opening a new argocd_app_degraded ticket for an
	// application whose previous one was resolved within this window, the
	// same rule AlertHandler.FlapCooldown applies to alerts. Now that a
	// recovered application's ticket is closed after RecoveredAfter instead
	// of absorbing re-degradations until its TTL, an application that
	// degrades again shortly after that close would otherwise get a new
	// ticket, a new announcement and a new diagnosis each time. Zero or
	// negative disables it.
	FlapCooldown time.Duration
}

// DefaultRecoveredAfter is how long a poller-created argocd_app_degraded
// ticket must have gone without a Degraded observation before a Healthy and
// Synced reading closes it. An application restarting in a loop reads Healthy
// between crashes; closing on the first such reading would open and announce
// a fresh ticket on every cycle.
const DefaultRecoveredAfter = 10 * time.Minute

// The only ArgoCD reading that counts as recovered. Anything else —
// Progressing, Suspended, Unknown, an empty field, OutOfSync — is not
// evidence that the incident is over.
const (
	argoHealthHealthy = "Healthy"
	argoSyncSynced    = "Synced"
)

// NewPoller creates a new service health poller.
func NewPoller(client *mctlclient.Client, store *ticket.Store, onTicket func(*ticket.Ticket)) *Poller {
	return &Poller{client: client, store: store, onTicket: onTicket, RecoveredAfter: DefaultRecoveredAfter}
}

// propagateResolve fans a local ticket resolution out to mctl-api, mirroring
// AlertHandler.OnResolve. Without it, tickets the poller closes itself (stale
// TTL GC, max-age force-resolve, AM reconcile, orphan prune) resolve only in
// local SQLite while the mctl-api incident record drifts to a permanent
// `analyzing`. reason is the GC reason that closed the ticket locally, so
// mctl-api records why each path resolved it. Fire-and-forget: ResolveAlert
// logs and swallows errors and the poll loop must not block on a remote write.
// ResolveAlert carries its own 10s context, so the goroutine is bounded even
// though propagateResolve takes no caller context.
func (p *Poller) propagateResolve(id, reason string) {
	if p.client == nil {
		return
	}
	go func() { _ = p.client.ResolveAlert(context.Background(), id, reason) }()
}

// Run starts the polling loop. Blocks until ctx is cancelled.
func (p *Poller) Run(ctx context.Context, interval time.Duration) {
	slog.Info("poller starting", "interval", interval)

	// Run immediately on start, then on interval.
	p.poll(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			slog.Info("poller stopped")
			return
		case <-ticker.C:
			p.poll(ctx)
		}
	}
}

// refreshState captures which ArgoCD service health refreshes succeeded
// this poll cycle. resolveStale uses it to avoid closing
// TypeArgoCDDegraded tickets whose underlying service status could not
// be checked — a stalled UpdatedAt in that case is telemetry gap, not
// recovery. AlertManager-based tickets are independent of mctl-api
// health and are always eligible for GC.
type refreshState struct {
	// allUnknown is true when the poller could not enumerate services
	// (ListServices failed). Every ArgoCDDegraded ticket must be skipped
	// in that cycle.
	allUnknown bool
	// failedServices holds "tenant/service" keys for services whose
	// GetServiceStatus call failed. Only consulted when allUnknown=false.
	failedServices map[string]bool
	// knownServices holds "tenant/service" keys for all services returned
	// by the most recent ListServices() call. Nil when allUnknown is true.
	knownServices map[string]bool
}

func (rs refreshState) argoRefreshed(tenant, service string) bool {
	if rs.allUnknown {
		return false
	}
	return !rs.failedServices[tenant+"/"+service]
}

func (p *Poller) poll(ctx context.Context) {
	state := p.pollDegraded(ctx)
	p.resolveStale(ctx, state)
	p.pruneOrphans(ctx, state)
	p.reconcileWithAlertManager(ctx)
	if breakdown, err := p.store.OpenTicketBreakdown(ctx); err == nil {
		setOpenTicketsGauge(breakdown)
	} else {
		slog.Warn("poller: open-ticket breakdown failed", "err", err)
	}
}

// openTicketStatuses are the statuses OpenTicketBreakdown counts: every
// status except the terminal resolved and suppressed.
var openTicketStatuses = []string{
	ticket.StatusOpen,
	ticket.StatusAnalyzing,
	ticket.StatusEscalated,
	ticket.StatusFixProposed,
	ticket.StatusFixApplied,
}

// ticketSources are all known ticket sources.
var ticketSources = []string{
	ticket.SourceAlertManager,
	ticket.SourcePolling,
	ticket.SourceGitHub,
	ticket.SourceGitHubWebhook,
	ticket.SourceManual,
}

// publishedOpenTickets holds the (status, source) pairs written to the
// OpenTickets gauge by the last setOpenTicketsGauge call, so pairs that drop
// out can be deleted without a Reset(). Only the poll loop calls
// setOpenTicketsGauge; the mutex keeps it safe if that ever changes.
var (
	publishedOpenTicketsMu sync.Mutex
	publishedOpenTickets   = map[ticket.StatusSourcePair]bool{}
)

// setOpenTicketsGauge publishes the breakdown. Every known (status, source)
// pair is written, at 0 when it has no tickets, so the gauge family never
// disappears when the agent has no open tickets. Before this, Reset() with an
// empty breakdown left no series at all, and MctlAgentMetricsAbsent fired 30
// minutes after the last open ticket closed (Dec 14 and Dec 18 2026).
//
// The final value of each series is computed first and written once, with no
// Reset(), so a concurrent scrape never sees an empty family or a transient 0
// for a pair that has tickets. A pair outside the known lists that has no
// tickets any more is deleted.
func setOpenTicketsGauge(breakdown map[ticket.StatusSourcePair]int) {
	want := make(map[ticket.StatusSourcePair]int, len(openTicketStatuses)*len(ticketSources)+len(breakdown))
	for _, status := range openTicketStatuses {
		for _, source := range ticketSources {
			want[ticket.StatusSourcePair{Status: status, Source: source}] = 0
		}
	}
	for k, v := range breakdown {
		want[k] = v
	}

	publishedOpenTicketsMu.Lock()
	defer publishedOpenTicketsMu.Unlock()
	for k, v := range want {
		metrics.OpenTickets.WithLabelValues(k.Status, k.Source).Set(float64(v))
	}
	for k := range publishedOpenTickets {
		if _, ok := want[k]; !ok {
			metrics.OpenTickets.DeleteLabelValues(k.Status, k.Source)
		}
	}
	published := make(map[ticket.StatusSourcePair]bool, len(want))
	for k := range want {
		published[k] = true
	}
	publishedOpenTickets = published
}

// pollDegraded scans all services for ArgoCD Degraded/Missing health,
// creating or touching tickets, closes its own tickets for applications it
// observes Healthy and Synced again (resolveRecovered), and returns the
// refresh outcome for downstream GC gating.
func (p *Poller) pollDegraded(ctx context.Context) refreshState {
	services, err := p.client.ListServices(ctx)
	if err != nil {
		slog.Error("poller: failed to list services", "error", err)
		return refreshState{allUnknown: true}
	}

	slog.Debug("poller: checking services", "count", len(services))

	failed := map[string]bool{}
	known := make(map[string]bool, len(services))
	var own ownDegradedTickets
	for _, svc := range services {
		team := svc.Team
		app := svc.App
		if team == "" || app == "" {
			continue
		}
		known[team+"/"+app] = true

		status, err := p.client.GetServiceStatus(ctx, team, app)
		if err != nil {
			slog.Warn("poller: failed to get status; will skip stale GC for this service",
				"team", team, "app", app, "error", err)
			failed[team+"/"+app] = true
			continue
		}

		if status.ArgoCD == nil {
			continue
		}

		health := status.ArgoCD.Health
		if health != "Degraded" && health != "Missing" {
			// Reached only with a status that was fetched and decoded and
			// that carries an ArgoCD block: a failed read, or one without
			// the block, took one of the `continue`s above and resolves
			// nothing.
			if health == argoHealthHealthy && status.ArgoCD.SyncStatus == argoSyncSynced {
				p.resolveRecovered(ctx, team, app, &own)
			}
			continue
		}

		// Dedup: check for existing open ticket.
		existing, err := p.store.FindDuplicate(ctx, team, app, ticket.TypeArgoCDDegraded, "")
		if err != nil {
			slog.Error("poller: dedup check failed", "error", err)
			continue
		}
		if existing != nil {
			// Bump UpdatedAt so stale-ticket GC and resolveRecovered see
			// the condition is still active.
			//
			// The duplicate is the newest unresolved ticket for the key,
			// whatever its source. When that is somebody else's — a manual
			// investigation of the same application — the poller's own
			// ticket must still get the heartbeat, or its frozen UpdatedAt
			// reads as "no Degraded observation" and the first Healthy
			// reading between two crashes closes it.
			if existing.Source != ticket.SourcePolling {
				if err := p.store.Touch(ctx, existing.ID); err != nil {
					slog.Error("poller: failed to touch ticket", "error", err, "id", existing.ID)
				}
			}
			if err := p.store.TouchUnresolvedBySource(ctx, team, app, ticket.TypeArgoCDDegraded, ticket.SourcePolling); err != nil {
				slog.Error("poller: failed to touch own tickets", "error", err, "team", team, "app", app)
			}
			continue
		}

		// Flap suppression, as in AlertHandler: an application whose ticket
		// was resolved moments ago and is Degraded again is the same
		// incident flapping, not a new one to announce and diagnose. A
		// failed lookup opens nothing this cycle — whether a ticket was just
		// resolved is unknown, not "no" — and the next cycle asks again.
		if p.FlapCooldown > 0 {
			recent, err := p.store.FindRecentlyResolved(ctx, team, app, ticket.TypeArgoCDDegraded, "", p.FlapCooldown)
			if err != nil {
				slog.Error("poller: flap cooldown check failed", "error", err, "team", team, "app", app)
				continue
			}
			if recent != nil {
				slog.Info("poller: suppressing re-degraded application within flap cooldown",
					"team", team, "app", app, "previous_ticket", recent.ID, "cooldown", p.FlapCooldown)
				continue
			}
		}

		t := &ticket.Ticket{
			Source:   ticket.SourcePolling,
			Type:     ticket.TypeArgoCDDegraded,
			Tenant:   team,
			Service:  app,
			Summary:  "ArgoCD app " + team + "-" + app + " health: " + health,
			Severity: ticket.SeverityWarning,
		}

		if err := p.store.Create(ctx, t); err != nil {
			slog.Error("poller: failed to create ticket", "error", err, "team", team, "app", app)
			continue
		}

		// Store status as evidence.
		_ = p.store.AddEvidence(ctx, t.ID, ticket.Evidence{
			Type:        "argocd_status",
			Content:     ticket.EvidenceJSON(status.ArgoCD),
			CollectedAt: time.Now().UTC(),
		})

		slog.Info("poller: ticket created",
			"id", t.ID, "team", team, "app", app, "health", health)

		if p.onTicket != nil {
			p.onTicket(t)
		}
	}
	return refreshState{failedServices: failed, knownServices: known}
}

// ownDegradedTickets is the poller's own unresolved argocd_app_degraded
// tickets, keyed "tenant/service", read at most once per poll cycle and only
// when some application is observed recovered. failed records that the read
// did not succeed: the set is then unknown, not empty, and nothing is
// resolved from it this cycle.
type ownDegradedTickets struct {
	loaded    bool
	failed    bool
	byService map[string][]*ticket.Ticket
}

func (o *ownDegradedTickets) load(ctx context.Context, store *ticket.Store) {
	if o.loaded {
		return
	}
	o.loaded = true
	open, err := store.ListOpen(ctx)
	if err != nil {
		o.failed = true
		slog.Error("poller: failed to list open tickets; recovered ArgoCD tickets stay open this cycle", "error", err)
		return
	}
	o.byService = map[string][]*ticket.Ticket{}
	for _, t := range open {
		// Own tickets only. An AlertManager ticket of the same type is
		// closed by AlertManager's resolve or by reconcileWithAlertManager,
		// which know whether that alert still fires; a manual one
		// (TriggerAnalysis) is an investigation somebody asked for.
		if t.Source != ticket.SourcePolling || t.Type != ticket.TypeArgoCDDegraded {
			continue
		}
		key := t.Tenant + "/" + t.Service
		o.byService[key] = append(o.byService[key], t)
	}
}

// resolveRecovered closes the poller's own argocd_app_degraded tickets for
// one application the poller has just observed Healthy and Synced.
//
// pollDegraded opens these tickets and used to have no way to close them: a
// recovered application simply stopped being touched, and the ticket waited
// for whichever TTL matched its status — a week for an app that was healthy
// again within minutes (ticket 288d5629).
//
// What it leaves alone, and why:
//   - analyzing: the pipeline is mid-run and will land the ticket in a state
//     the next cycle can judge; resolving under it races its own writes.
//   - fix_proposed, fix_applied, and any ticket with a PR recorded: a pull
//     request is open (or merged) against it, and closing the ticket would
//     strand that PR with no ticket the approve command accepts.
//   - a ticket touched within RecoveredAfter: see DefaultRecoveredAfter.
//
// The write is guarded on the status that was read, so a transition that
// landed in between wins. The other direction is guarded too: an open ticket
// may still be queued for a pipeline slot, and the pipeline starts its run
// with Store.SetStatusFromStatus, which refuses a ticket this pass has
// resolved meanwhile instead of reopening it.
//
// The grace only bridges flaps shorter than RecoveredAfter. Once the ticket
// is closed, FlapCooldown keeps a re-degradation inside that further window
// from opening a new one; a flap slower than both gets a new ticket each
// time, which is the same trade the AlertManager path makes.
func (p *Poller) resolveRecovered(ctx context.Context, team, app string, own *ownDegradedTickets) {
	if p.RecoveredAfter <= 0 {
		return
	}
	own.load(ctx, p.store)
	if own.failed {
		return
	}
	for _, t := range own.byService[team+"/"+app] {
		switch t.Status {
		case ticket.StatusOpen, ticket.StatusEscalated:
		default:
			continue
		}
		if t.PRNumber != 0 || t.PRURL != "" {
			continue
		}
		if time.Since(t.UpdatedAt) < p.RecoveredAfter {
			continue
		}
		const reason = "Auto-resolved: ArgoCD reports the application Healthy and Synced again"
		resolved, err := p.store.ResolveByIDFromStatus(ctx, t.ID, t.Status, reason)
		if err != nil {
			slog.Warn("poller: recovered-app resolve failed", "ticket", t.ID, "err", err)
			continue
		}
		if !resolved {
			slog.Debug("poller: recovered-app resolve no-op, ticket advanced concurrently", "id", t.ID)
			continue
		}
		metrics.ArgoRecoveredResolved.Inc()
		p.propagateResolve(t.ID, reason)
		slog.Info("poller: resolved ticket for a recovered application",
			"ticket", t.ID, "tenant", t.Tenant, "service", t.Service, "status", t.Status)
	}
}

// heartbeatTicketTypes lists ticket types whose creation path has a
// paired Touch-on-duplicate heartbeat in this package. Only these types
// are eligible for auto-resolve by UpdatedAt age — for any other type,
// a stale UpdatedAt does not necessarily mean the underlying signal
// stopped, because the source may not refresh UpdatedAt on recurring
// events.
//
// Adding a new ticket type here requires that its source also calls
// store.Touch on every duplicate/repeat event.
var heartbeatTicketTypes = map[string]bool{
	ticket.TypeArgoCDDegraded:      true, // Touch in pollDegraded
	ticket.TypePodCrashloop:        true, // Touch in alerthandler
	ticket.TypeResourceLimit:       true, // Touch in alerthandler
	ticket.TypeWorkflowFailed:      true, // Touch in alerthandler
	ticket.TypeGeneric:             true, // Touch in alerthandler
	ticket.TypeGitHubActionsFailed: true, // Touch in github_webhook
}

// heartbeatTicketSources lists ticket sources that emit heartbeats.
// SourceManual (used by Pipeline.TriggerAnalysis for user-initiated
// investigations) has no recurring signal and must never be auto-
// resolved by age — otherwise a paused pipeline or a long-running
// investigation would be silently closed.
var heartbeatTicketSources = map[string]bool{
	ticket.SourceAlertManager:  true,
	ticket.SourcePolling:       true,
	ticket.SourceGitHubWebhook: true,
}

// eligibleType reports whether the given ticket type is GC-eligible
// (i.e. its source emits a Touch heartbeat on every recurring event).
func (p *Poller) eligibleType(typ string) bool {
	return heartbeatTicketTypes[typ]
}

// eligibleSource reports whether the given ticket source emits heartbeats
// that keep UpdatedAt current while the underlying signal is active.
func (p *Poller) eligibleSource(src string) bool {
	return heartbeatTicketSources[src]
}

// resolveStale closes open tickets whose UpdatedAt has not advanced
// within StaleAfter. UpdatedAt is refreshed on each duplicate-signal
// hit (see alerthandler.go, github_webhook.go, and pollDegraded
// above), so a frozen UpdatedAt means the underlying signal has
// stopped recurring.
//
// Only tickets in StatusOpen are considered — tickets the pipeline is
// actively analyzing or fixing keep their UpdatedAt current through
// their own status transitions, and we never want to close those out
// from under the pipeline.
//
// Only ticket types listed in heartbeatTicketTypes are GC-eligible.
// Anything else might not refresh UpdatedAt on recurring signals and
// would be false-resolved on age alone.
//
// For TypeArgoCDDegraded tickets, GC is further gated on the current
// cycle having reached the underlying service. If mctl-api could not
// enumerate services or the specific service's health fetch failed,
// the ticket is skipped this cycle — its stalled UpdatedAt is a
// telemetry gap, not real recovery. The other heartbeat-enabled types
// do not depend on mctl-api reachability and are GC'd purely by
// UpdatedAt, so a partial poller outage does not block noise cleanup.
func (p *Poller) resolveStale(ctx context.Context, state refreshState) {
	// Every duration that appears in the thresholds map below must appear here
	// too, or configuring only that one leaves the whole GC pass short-circuited.
	if p.StaleAfter <= 0 && p.AnalyzingAfter <= 0 && p.EscalatedAfter <= 0 && p.FixProposedAfter <= 0 && p.MaxAnalyzingAge <= 0 {
		return
	}
	open, err := p.store.ListOpen(ctx)
	if err != nil {
		slog.Error("poller: failed to list open tickets for stale GC", "error", err)
		return
	}

	thresholds := map[string]time.Duration{
		ticket.StatusOpen:        p.StaleAfter,
		ticket.StatusAnalyzing:   p.AnalyzingAfter,
		ticket.StatusEscalated:   p.EscalatedAfter,
		ticket.StatusFixProposed: p.FixProposedAfter,
	}

	for _, t := range open {
		// Absolute age cap for analyzing tickets — not reset by flapping alert
		// heartbeats (uses CreatedAt, not UpdatedAt). Takes precedence over the
		// UpdatedAt-based AnalyzingAfter check below so a flapping alert that
		// keeps UpdatedAt fresh can't hold a ticket open indefinitely.
		// SourceManual tickets (user-initiated investigations) are excluded —
		// same contract as the regular stale GC below.
		if t.Status == ticket.StatusAnalyzing && p.MaxAnalyzingAge > 0 && p.eligibleSource(t.Source) {
			if time.Since(t.CreatedAt) > p.MaxAnalyzingAge {
				age := time.Since(t.CreatedAt).Round(time.Hour)
				reason := fmt.Sprintf(
					"Auto-resolved: stuck in analyzing for %s (max_age=%s); any re-fire will open a new ticket",
					age, p.MaxAnalyzingAge,
				)
				resolved, err := p.store.ResolveByIDFromStatus(ctx, t.ID, t.Status, reason)
				if err != nil {
					slog.Warn("poller: max-age force-resolve failed", "ticket", t.ID, "err", err)
					continue
				}
				if resolved {
					metrics.StaleTTLResolved.WithLabelValues(string(t.Status)).Inc()
					p.propagateResolve(t.ID, reason)
					slog.Info("poller: force-resolved stuck analyzing ticket",
						"ticket", t.ID, "tenant", t.Tenant, "service", t.Service,
						"type", t.Type, "created_at", t.CreatedAt, "age", age)
				}
				continue
			}
		}

		cutoff, ok := thresholds[t.Status]
		if !ok || cutoff <= 0 {
			continue
		}
		if !p.eligibleSource(t.Source) {
			slog.Debug("poller: skipping stale GC, ticket source has no heartbeat",
				"id", t.ID, "source", t.Source)
			continue
		}
		if !p.eligibleType(t.Type) {
			slog.Debug("poller: skipping stale GC, ticket type has no heartbeat",
				"id", t.ID, "type", t.Type)
			continue
		}
		if t.Type == ticket.TypeArgoCDDegraded && !state.argoRefreshed(t.Tenant, t.Service) {
			slog.Debug("poller: skipping ArgoCDDegraded stale GC, refresh not confirmed",
				"id", t.ID, "tenant", t.Tenant, "service", t.Service)
			continue
		}
		if time.Since(t.UpdatedAt) < cutoff {
			continue
		}

		age := time.Since(t.UpdatedAt).Round(time.Hour)

		if t.Status == ticket.StatusOpen {
			// StatusOpen: existing behavior — no reason appended to analysis.
			resolved, err := p.store.ResolveByID(ctx, t.ID)
			if err != nil {
				slog.Error("poller: failed to auto-resolve stale ticket",
					"error", err, "id", t.ID)
				continue
			}
			if !resolved {
				slog.Debug("poller: stale GC no-op, ticket advanced concurrently",
					"id", t.ID)
				continue
			}
			metrics.StaleTTLResolved.WithLabelValues(string(t.Status)).Inc()
			p.propagateResolve(t.ID, "Auto-resolved by stale TTL GC (status=open)")
			slog.Info("poller: auto-resolved stale ticket",
				"id", t.ID, "tenant", t.Tenant, "service", t.Service,
				"type", t.Type, "last_updated", t.UpdatedAt, "stale_after", p.StaleAfter)
		} else {
			reason := fmt.Sprintf(
				"Auto-resolved by stale TTL GC (status=%s, age=%s, threshold=%s)",
				t.Status, age, cutoff,
			)
			resolved, err := p.store.ResolveByIDFromStatus(ctx, t.ID, t.Status, reason)
			if err != nil {
				slog.Warn("poller: stale TTL resolve failed", "ticket", t.ID, "err", err)
				continue
			}
			if !resolved {
				slog.Debug("poller: stale GC no-op, ticket advanced concurrently",
					"id", t.ID)
				continue
			}
			metrics.StaleTTLResolved.WithLabelValues(string(t.Status)).Inc()
			p.propagateResolve(t.ID, reason)
			slog.Info("poller: stale TTL resolved",
				"ticket", t.ID, "status", t.Status, "age", age, "threshold", cutoff)
		}
	}
}

// reconcileWithAlertManager checks each open AlertManager-sourced ticket's
// fingerprint against the current active alert set. If a ticket's fingerprint
// is absent and the ticket is old enough (AMReconcileMinAge), it is resolved.
// The pass is skipped entirely on any AM error or empty active set.
func (p *Poller) reconcileWithAlertManager(ctx context.Context) {
	if !p.AMReconcileEnabled {
		return
	}
	if p.AMClient == nil {
		return
	}
	active, err := p.AMClient.ActiveFingerprints(ctx)
	if err != nil {
		slog.Warn("poller: AM reconcile skipped, fetch failed", "err", err)
		metrics.CleanupSkipped.WithLabelValues("am_fetch_error").Inc()
		return
	}
	if len(active) == 0 {
		slog.Warn("poller: AM reconcile skipped, empty active alert set")
		metrics.CleanupSkipped.WithLabelValues("am_empty_set").Inc()
		return
	}

	open, err := p.store.ListOpen(ctx)
	if err != nil {
		slog.Error("poller: AM reconcile failed to list open tickets", "err", err)
		return
	}

	for _, t := range open {
		if t.Source != ticket.SourceAlertManager {
			continue
		}
		if t.AlertFingerprint == "" {
			continue // pre-Phase-2 ticket; leave to Phase 1 TTL GC
		}
		switch t.Status {
		case ticket.StatusOpen, ticket.StatusAnalyzing, ticket.StatusEscalated, ticket.StatusFixProposed:
		default:
			continue
		}
		// AlertHandler deduplicates by (tenant, service, type, alertName)
		// so a single ticket can represent multiple concurrent AM alerts
		// (same alertname, e.g. on two pods) with different fingerprints.
		// Resolve only when ALL of the
		// ticket's fingerprints are absent from the active set; if any
		// one is still firing, the underlying incident is still real.
		anyStillFiring := false
		for _, fp := range strings.Split(t.AlertFingerprint, ",") {
			fp = strings.TrimSpace(fp)
			if fp == "" {
				continue
			}
			if _, ok := active[fp]; ok {
				anyStillFiring = true
				break
			}
		}
		if anyStillFiring {
			continue
		}
		if time.Since(t.UpdatedAt) < p.AMReconcileMinAge {
			continue // age gate against transient flap windows
		}
		reason := fmt.Sprintf(
			"Auto-resolved by AM reconcile (fingerprints=%s, last_seen_active=%s)",
			t.AlertFingerprint, t.UpdatedAt.Format(time.RFC3339),
		)
		resolved, err := p.store.ResolveByIDFromStatus(ctx, t.ID, t.Status, reason)
		if err != nil {
			slog.Warn("poller: AM reconcile resolve failed", "ticket", t.ID, "err", err)
			continue
		}
		if !resolved {
			slog.Debug("poller: AM reconcile no-op, ticket advanced concurrently", "id", t.ID)
			continue
		}
		metrics.AMReconcileResolved.Inc()
		p.propagateResolve(t.ID, reason)
		slog.Info("poller: AM reconcile resolved",
			"ticket", t.ID, "fingerprint", t.AlertFingerprint,
			"status", t.Status, "tenant", t.Tenant, "service", t.Service)
	}
}

// pruneOrphans auto-resolves open tickets whose (tenant, service) is not
// present in the current service inventory, after OrphanAfter has elapsed.
// It is skipped when OrphanAfter <= 0 (disabled) or when the inventory is
// stale (allUnknown=true).
//
// Restricted to SourcePolling: pollDegraded (the only creator of
// SourcePolling tickets) sets Tenant/Service directly from the same
// ListServices() response that knownServices is built from, so the
// membership check is comparing like with like and can correctly detect
// a service that existed at ticket-creation time but was since removed.
//
// SourceAlertManager tickets still do NOT reach this check, and that
// exclusion is DELIBERATELY RETAINED pending its own review — do not
// re-enable pruning for SourceAlertManager alongside an unrelated change.
//
// What this comment used to document as the reason for the exclusion — that
// extractService(pod), for any base-service chart deployment, returns
// "{release}-base-service" (the chart's fullname, e.g.
// "labs-mctl-telegram-base-service") rather than mctl-api's bare registered
// app name ("mctl-telegram"), so the membership check could never match a
// legitimately-existing service — is now resolved AT INGESTION: processAlert
// (internal/monitor/alerthandler.go) canonicalises the resolved service name
// through internal/svcname before a ticket is ever created, so a pod-scoped
// AlertManager ticket's Service is already the registry's app name.
//
// The exclusion nonetheless stays, because one AlertManager path is not
// covered by that canonicalisation: TypeArgoCDDegraded sets Service from the
// ArgoCD Application name ("{tenant}-{app}", e.g. "admins-mctl-agent"),
// which carries no base-service chart-fullname signature for svcname to
// strip, so it passes through unchanged — still "admins-mctl-agent" against
// the registry's "mctl-agent" (observed live: admins-mctl-agent genuinely
// OutOfSync, closed as "orphaned" roughly once a day, before this exclusion
// existed). Re-enabling pruning for SourceAlertManager needs that case
// handled too, plus its own risk assessment; it is left for a follow-up.
//
// The correct closure path for AlertManager-sourced tickets remains
// reconcileWithAlertManager, which checks the real AlertManager active-alert
// fingerprint set instead of a name-inventory heuristic, backstopped by the
// MaxAnalyzingAge / AnalyzingAfter / FixProposedAfter TTLs for tickets no
// skill resolves.
func (p *Poller) pruneOrphans(ctx context.Context, state refreshState) {
	if p.OrphanAfter <= 0 {
		return
	}
	if state.allUnknown {
		slog.Warn("poller: orphan prune skipped, service inventory unknown")
		metrics.CleanupSkipped.WithLabelValues("am_unknown").Inc()
		return
	}
	// An empty inventory is indistinguishable from a partial outage that
	// returned HTTP 200 with no items. Resolving every open ticket on
	// that basis would mass-close active incidents — guard accordingly.
	if len(state.knownServices) == 0 {
		slog.Warn("poller: orphan prune skipped, service inventory is empty")
		metrics.CleanupSkipped.WithLabelValues("empty_inventory").Inc()
		return
	}

	open, err := p.store.ListOpen(ctx)
	if err != nil {
		slog.Error("poller: failed to list tickets for orphan pruning", "error", err)
		return
	}

	for _, t := range open {
		switch t.Status {
		case ticket.StatusOpen, ticket.StatusAnalyzing, ticket.StatusEscalated, ticket.StatusFixProposed:
		default:
			continue
		}
		// Orphan pruning is an inventory-membership check; only
		// SourcePolling tickets have a Service field guaranteed to use
		// the same naming as the inventory it's being checked against
		// (see the pruneOrphans doc comment). GitHub webhook tickets,
		// manual tickets, and AlertManager tickets all carry names in
		// a different namespace and must never be auto-resolved here.
		if t.Source != ticket.SourcePolling {
			continue
		}
		if state.knownServices[t.Tenant+"/"+t.Service] {
			continue
		}
		if time.Since(t.UpdatedAt) < p.OrphanAfter {
			continue
		}

		const reason = "Auto-resolved: service does not exist (likely synthetic / orphaned alert)"
		resolved, err := p.store.ResolveByIDFromStatus(ctx, t.ID, t.Status, reason)
		if err != nil {
			slog.Warn("poller: orphan prune failed", "ticket", t.ID, "err", err)
			continue
		}
		if !resolved {
			slog.Debug("poller: orphan prune no-op, ticket advanced concurrently", "id", t.ID)
			continue
		}
		metrics.OrphanPruned.Inc()
		p.propagateResolve(t.ID, reason)
		slog.Info("poller: orphan-pruned",
			"ticket", t.ID, "tenant", t.Tenant, "service", t.Service,
			"status", t.Status, "age", time.Since(t.UpdatedAt).Round(time.Hour))
	}
}
