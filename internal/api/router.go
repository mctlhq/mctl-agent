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

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/mctlhq/mctl-agent/internal/botstart"
	"github.com/mctlhq/mctl-agent/internal/ctxutil"
	"github.com/mctlhq/mctl-agent/internal/fixer"
	"github.com/mctlhq/mctl-agent/internal/mcp"
	_ "github.com/mctlhq/mctl-agent/internal/metrics"
	"github.com/mctlhq/mctl-agent/internal/notify"
	"github.com/mctlhq/mctl-agent/internal/pipeline"
	"github.com/mctlhq/mctl-agent/internal/scoutspike"
	"github.com/mctlhq/mctl-agent/internal/skill/remote"
	"github.com/mctlhq/mctl-agent/internal/ticket"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// maxWebhookBodyBytes bounds inbound webhook payloads. Telegram and
// AlertManager payloads are a few KB at most; 1MB leaves generous headroom
// while stopping an oversized body from being read fully into memory.
const maxWebhookBodyBytes = 1 << 20 // 1MB

// Options holds all dependencies for the API router.
type Options struct {
	Store         *ticket.Store
	Pipeline      *pipeline.Pipeline
	Telegram      *notify.Telegram
	GitHub        *fixer.GitHubFixer
	RemoteManager *remote.Manager
	// APIToken, when set, is required as Authorization: Bearer on operator
	// control-plane routes (tickets, skills, MCP).
	APIToken string
	// TelegramWebhookSecret, when set, must match X-Telegram-Bot-Api-Secret-Token.
	TelegramWebhookSecret string
	// AlertWebhookToken, when set, is required as Authorization: Bearer on
	// POST /api/v1/alerts.
	AlertWebhookToken string
	// OnAlert is called when AlertManager sends an alert.
	OnAlert func(w http.ResponseWriter, r *http.Request)
	// OnGitHubWebhook handles GitHub webhook events (optional).
	OnGitHubWebhook func(w http.ResponseWriter, r *http.Request)
	// BotStart forwards a private /start to mctl-telegram's bot-start
	// bridge. Nil (or disabled) still consumes the /start.
	BotStart *botstart.Forwarder
	// ScoutSpikes handles scout:create callbacks. Nil refuses them.
	ScoutSpikes *scoutspike.Service
}

// NewRouter creates the HTTP router.
func NewRouter(opts Options) http.Handler {
	// The webhook secret and the chat allowlist must be configured together
	// (see telegramWebhookHandler); surface the mismatch once at startup so
	// operators see it in boot logs instead of only in a per-request WARN
	// the first time someone messages the bot.
	if (opts.TelegramWebhookSecret != "") != opts.Telegram.HasChatAllowlist() {
		slog.Warn("telegram command auth misconfigured at startup: set both TELEGRAM_WEBHOOK_SECRET and TELEGRAM_CHAT_ID (or neither, for local dev) — commands will be rejected until fixed",
			"webhook_secret_set", opts.TelegramWebhookSecret != "",
			"chat_allowlist_set", opts.Telegram.HasChatAllowlist())
	}

	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middleware.Recoverer)

	// Health checks.
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	r.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	})
	r.Handle("/metrics", promhttp.Handler())

	// AlertManager webhook (in-cluster). Token-gated when configured so the
	// public ingress cannot spoof firing alerts.
	if opts.OnAlert != nil {
		r.Post("/api/v1/alerts", requireBearerFunc(opts.AlertWebhookToken, opts.OnAlert))
	}

	// GitHub Actions webhook (HMAC inside the handler).
	if opts.OnGitHubWebhook != nil {
		r.Post("/api/v1/github-webhook", opts.OnGitHubWebhook)
	}

	// Telegram webhook (secret_token + allowlisted chat).
	r.Post("/api/v1/telegram", telegramWebhookHandler(opts))

	r.Group(func(r chi.Router) {
		r.Use(requireBearer(opts.APIToken))

		r.Get("/api/v1/tickets", ticketListHandler(opts.Store))
		r.Get("/api/v1/skills", skillListHandler(opts.Pipeline))
		r.Get("/api/v1/skills/{name}/metrics", skillMetricsHandler(opts.Pipeline))

		if opts.RemoteManager != nil {
			r.Post("/api/v1/skills/register", remoteSkillRegisterHandler(opts.RemoteManager))
			r.Delete("/api/v1/skills/{name}", remoteSkillUnregisterHandler(opts.RemoteManager))
			r.Get("/api/v1/skills/remote", remoteSkillListHandler(opts.RemoteManager))
		}

		mcpServer := mcp.NewServer(opts.Pipeline)
		r.Post("/mcp", mcpServer.ServeHTTP)
	})

	return r
}

func ticketListHandler(store *ticket.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		status := strings.TrimSpace(q.Get("status"))
		tenant := strings.TrimSpace(q.Get("tenant"))
		service := strings.TrimSpace(q.Get("service"))

		// Filters applied in SQL before the limit: narrow queries
		// (e.g. `?tenant=platform-db&service=shared`) return every
		// match even when the table is much larger than 100 rows.
		tickets, err := store.ListByFilters(r.Context(), status, tenant, service, 100)
		if err != nil {
			slog.Error("ticket list query failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
			return
		}

		writeJSON(w, http.StatusOK, map[string]interface{}{
			"items": tickets,
			"count": len(tickets),
		})
	}
}

func telegramWebhookHandler(opts Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !telegramSecretOK(r, opts.TelegramWebhookSecret) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxWebhookBodyBytes)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "failed to read body", http.StatusBadRequest)
			return
		}

		var update notify.TelegramUpdate
		if err := json.Unmarshal(body, &update); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}

		if update.CallbackQuery != nil {
			handleTelegramCallback(r.Context(), update.CallbackQuery, opts)
			w.WriteHeader(http.StatusOK)
			return
		}

		if update.Message == nil || update.Message.Text == "" {
			w.WriteHeader(http.StatusOK)
			return
		}

		// A private /start is a client opening the login bot, not an
		// operator command, so it is handled before the chat allowlist: the
		// webhook secret above already proves Telegram delivered it. Only
		// the update id, the sender id and the message date are forwarded —
		// never the text — and the forward runs in the background so
		// Telegram gets its 200 immediately. The /start is consumed here in
		// every case, including the operator's own chat, so it never reaches
		// command handling.
		if notify.IsPrivateChat(update) && notify.IsStartCommand(update) {
			telegramID := update.Message.Chat.ID
			if update.Message.From != nil && update.Message.From.ID != 0 {
				telegramID = update.Message.From.ID
			}
			// date is required on a Message; a missing or zero one would
			// otherwise be recorded as 1970. Receipt time is the closest
			// honest substitute — the webhook is delivered within seconds.
			observedAt := time.Unix(update.Message.Date, 0)
			if update.Message.Date <= 0 {
				observedAt = time.Now()
			}
			opts.BotStart.Forward(update.UpdateID, telegramID, observedAt)
			w.WriteHeader(http.StatusOK)
			return
		}

		// The webhook secret and the chat allowlist authenticate different
		// things: the secret proves the request came via Telegram's
		// delivery, the allowlist proves who sent the message. Production
		// needs both — with only an allowlist, a direct POST with a
		// spoofed chat.id passes; with only a secret, any Telegram user
		// who finds the bot can issue commands. Fail closed in every other
		// case: commands only execute when both are configured. Neither
		// configured no longer opens a "local dev" bypass — an unconfigured
		// webhook secret must not run commands.
		if opts.TelegramWebhookSecret == "" || !opts.Telegram.HasChatAllowlist() {
			slog.Warn("telegram command rejected: set both TELEGRAM_WEBHOOK_SECRET and TELEGRAM_CHAT_ID",
				"webhook_secret_set", opts.TelegramWebhookSecret != "",
				"chat_allowlist_set", opts.Telegram.HasChatAllowlist())
			w.WriteHeader(http.StatusOK)
			return
		}

		if opts.Telegram != nil && !opts.Telegram.CommandChatAllowed(update.Message.Chat.ID) {
			// No chat id: a non-allowlisted chat is a client, and its id is
			// personal data that has no place in operator logs.
			slog.Warn("telegram command from non-allowlisted chat",
				"chat_type", update.Message.Chat.Type)
			w.WriteHeader(http.StatusOK)
			return
		}

		cmd := notify.ParseCommand(update.Message.Text)
		if cmd == nil {
			w.WriteHeader(http.StatusOK)
			return
		}

		tenant, operator := opts.Telegram.CommandScope(update.Message.Chat.ID)
		handleTelegramCommand(r.Context(), cmd, opts, commandScope{tenant: tenant, operator: operator})
		w.WriteHeader(http.StatusOK)
	}
}

// handleTelegramCommand runs synchronously on the request goroutine — the
// handler doesn't write its response until this returns — so threading
// r.Context() through changes nothing about when replies happen. It only
// adds cancellation if the webhook caller disconnects before the command
// (a GitHub merge/close) finishes, instead of letting it run unbounded.
func handleTelegramCommand(ctx context.Context, cmd *notify.TelegramCommand, opts Options, scope commandScope) {
	if !scope.operator && scope.tenant == "" {
		// Allowlisted but with no single tenant (or not allowlisted at all):
		// nothing this chat may see or change.
		slog.Warn("telegram command from chat without a tenant scope", "command", cmd.Command)
		return
	}
	if !scope.operator && !tenantCommands[cmd.Command] {
		_ = opts.Telegram.SendText("/" + cmd.Command + " is only available in the operator chat")
		return
	}

	// Reads and the GitHub calls stay on ctx — cancelling those when the
	// caller disconnects is the point. The status writes below do not: they
	// record an external side effect that already happened (a merged or
	// closed PR), and a cancelled write would leave the ticket claiming the
	// opposite of what GitHub now shows.
	//
	// persist derives its detached context per call, not once for the whole
	// handler: the 30s ceiling has to cover the write, and a ceiling started
	// before a slow GitHub round-trip could already be spent by the time the
	// write runs — reintroducing the very failure detachment prevents.
	persist := func(t *ticket.Ticket) {
		writeCtx, cancelWrite := ctxutil.DetachedWrite(ctx)
		defer cancelWrite()
		if err := opts.Store.Update(writeCtx, t); err != nil {
			slog.Error("failed to persist ticket state after command",
				"command", cmd.Command, "ticket", t.ID, "error", err)
		}
	}

	switch cmd.Command {
	case "status":
		tickets, err := opts.Store.ListOpen(ctx)
		if err != nil {
			slog.Error("failed to list tickets for /status", "error", err)
			return
		}
		_ = opts.Telegram.SendStatus(scope.filter(tickets))

	case "ticket":
		t, miss := findTicketByPrefix(ctx, opts.Store, cmd.TicketID, scope)
		if t == nil {
			_ = opts.Telegram.SendText(miss)
			return
		}
		_ = opts.Telegram.SendTicketDetail(t)

	case "approve":
		t, miss := findTicketByPrefix(ctx, opts.Store, cmd.TicketID, scope)
		if t == nil {
			_ = opts.Telegram.SendText(miss)
			return
		}
		// Only a ticket whose fix is still a proposal may be approved. A
		// resolved or suppressed ticket keeps its PR number, and merging that
		// PR would ship a fix nobody is waiting for any more — or one an
		// operator already rejected.
		if t.Status != ticket.StatusFixProposed {
			_ = opts.Telegram.SendText("Ticket " + cmd.TicketID + " is " + t.Status + "; only a " + ticket.StatusFixProposed + " ticket can be approved")
			return
		}
		if t.PRNumber == 0 {
			_ = opts.Telegram.SendText("No PR associated with ticket " + cmd.TicketID)
			return
		}
		if err := opts.GitHub.MergePR(ctx, t.PRNumber); err != nil {
			_ = opts.Telegram.SendText("Failed to merge PR: " + err.Error())
			return
		}
		t.Status = ticket.StatusFixApplied
		persist(t)
		_ = opts.Telegram.SendText("PR #" + strings.TrimSpace(fmt.Sprint(t.PRNumber)) + " merged for " + t.Service)

	case "reject":
		t, miss := findTicketByPrefix(ctx, opts.Store, cmd.TicketID, scope)
		if t == nil {
			_ = opts.Telegram.SendText(miss)
			return
		}
		if t.PRNumber > 0 {
			_ = opts.GitHub.ClosePR(ctx, t.PRNumber, cmd.Reason)
		}
		t.Status = ticket.StatusSuppressed
		persist(t)
		_ = opts.Telegram.SendText("Ticket " + cmd.TicketID + " rejected: " + cmd.Reason)

	case "ignore":
		t, miss := findTicketByPrefix(ctx, opts.Store, cmd.TicketID, scope)
		if t == nil {
			_ = opts.Telegram.SendText(miss)
			return
		}
		t.Status = ticket.StatusSuppressed
		persist(t)
		_ = opts.Telegram.SendText("Ticket " + cmd.TicketID + " suppressed")

	case "pause":
		opts.Pipeline.Pause()
		_ = opts.Telegram.SendText("Pipeline paused. Use /resume to restart.")

	case "resume":
		opts.Pipeline.Resume()
		_ = opts.Telegram.SendText("Pipeline resumed.")

	case "digest":
		asOf := time.Now().UTC()
		open, err := opts.Store.ListOpen(ctx)
		if err != nil {
			_ = opts.Telegram.SendText("Failed to load tickets: " + err.Error())
			return
		}
		resolved := notify.DigestCount(opts.Store.CountResolvedInWindowAt(ctx, asOf, notify.DigestWindow))
		prs := notify.DigestCount(opts.Store.CountPRsInWindowAt(ctx, asOf, notify.DigestWindow))
		_ = opts.Telegram.SendDailyDigest(asOf, notify.DigestOnDemand, open, resolved, prs)
	}
}

// tenantCommands are the commands a tenant chat may run: each acts on one
// ticket or lists tickets, and is confined to the chat's tenant below.
// Everything else (pause, resume, digest, and any command added later) acts
// on the whole agent and is operator-only. An allow-list, so a new command
// is operator-only until someone decides it is tenant-safe.
var tenantCommands = map[string]bool{
	"status":  true,
	"ticket":  true,
	"approve": true,
	"reject":  true,
	"ignore":  true,
}

// commandScope is what the chat a command came from may act on: everything
// (the operator chat) or one tenant's tickets (a tenant chat).
type commandScope struct {
	tenant   string
	operator bool
}

func (s commandScope) allows(t *ticket.Ticket) bool {
	return s.operator || (s.tenant != "" && t.Tenant == s.tenant)
}

func (s commandScope) filter(tickets []*ticket.Ticket) []*ticket.Ticket {
	if s.operator {
		return tickets
	}
	out := make([]*ticket.Ticket, 0, len(tickets))
	for _, t := range tickets {
		if s.allows(t) {
			out = append(out, t)
		}
	}
	return out
}

// findTicketByPrefix resolves the ticket ID typed into a bot command: a full
// ID or a unique prefix of one (the bot shows the first 8 characters). The
// search covers the whole table, not a recent window, and is confined to the
// chat's tenant. When no single ticket matches it returns nil and the reply
// to send.
//
// A ticket outside the chat's scope reads as "not found", the same as one
// that does not exist, so a tenant chat cannot probe another tenant's IDs.
func findTicketByPrefix(ctx context.Context, store *ticket.Store, prefix string, scope commandScope) (*ticket.Ticket, string) {
	notFound := "Ticket not found: " + prefix

	if t, err := store.Get(ctx, prefix); err == nil {
		if !scope.allows(t) {
			return nil, notFound
		}
		return t, ""
	} else if !errors.Is(err, sql.ErrNoRows) {
		slog.Error("ticket lookup failed", "error", err)
		return nil, "Ticket lookup failed, try again"
	}

	matches, err := store.FindByIDPrefix(ctx, prefix, scope.tenant)
	if err != nil {
		slog.Error("ticket prefix lookup failed", "error", err)
		return nil, "Ticket lookup failed, try again"
	}
	switch len(matches) {
	case 0:
		return nil, notFound
	case 1:
		// Get loads evidence; the list query does not. Re-read so callers
		// see the same ticket shape either way.
		t, err := store.Get(ctx, matches[0].ID)
		if err != nil {
			slog.Error("ticket lookup failed", "error", err)
			return nil, "Ticket lookup failed, try again"
		}
		if !scope.allows(t) {
			return nil, notFound
		}
		return t, ""
	default:
		return nil, "Ticket ID " + prefix + " is ambiguous, use more characters"
	}
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func skillListHandler(pipe *pipeline.Pipeline) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		skills := pipe.Registry().List()
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"items": skills,
			"count": len(skills),
		})
	}
}

func skillMetricsHandler(pipe *pipeline.Pipeline) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := chi.URLParam(r, "name")
		if name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "skill name required"})
			return
		}
		m := pipe.Metrics()
		if m == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "metrics not enabled"})
			return
		}
		snap, err := m.GetSnapshot(name)
		if err != nil {
			slog.Error("reading skill metrics failed", "skill", name, "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read skill metrics"})
			return
		}
		writeJSON(w, http.StatusOK, snap)
	}
}

func remoteSkillRegisterHandler(mgr *remote.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var reg remote.Registration
		if err := json.NewDecoder(r.Body).Decode(&reg); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
			return
		}
		if err := mgr.Register(reg); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{
			"status":  "registered",
			"name":    reg.Name,
			"message": "Remote skill registered successfully",
		})
	}
}

func remoteSkillUnregisterHandler(mgr *remote.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := chi.URLParam(r, "name")
		if !mgr.Unregister(name) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "remote skill not found: " + name})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "unregistered", "name": name})
	}
}

func remoteSkillListHandler(mgr *remote.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		regs := mgr.List()
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"items": regs,
			"count": len(regs),
		})
	}
}

// callbackDataForLog bounds callback data for logging. The Bot API caps it at
// 64 bytes, so anything longer did not come from a real button.
func callbackDataForLog(data string) string {
	const max = 64
	if len(data) > max {
		return data[:max] + "...(truncated)"
	}
	return data
}

// answerCallback stops the client spinner and logs a failed answer, which
// would otherwise leave the press looking like it did nothing.
func answerCallback(ctx context.Context, opts Options, id, text string) {
	if err := opts.Telegram.AnswerCallbackQuery(ctx, id, text); err != nil {
		slog.Warn("telegram callback answer failed", "error", err)
	}
}

// handleTelegramCallback handles an inline-button press. Refusals log only a
// reason and chat type, never chat or user ids. A press from a chat or user
// that is not allowed gets no Telegram call at all.
func handleTelegramCallback(ctx context.Context, cq *notify.TelegramCallbackQuery, opts Options) {
	refuse := func(reason string, chatType string) {
		slog.Warn("telegram callback refused", "reason", reason, "chat_type", chatType)
	}
	// Every press is logged on arrival, so a tap that produces no visible
	// result can be told apart from one Telegram never delivered.
	slog.Info("telegram callback received", "data", callbackDataForLog(cq.Data), "has_message", cq.Message != nil)
	if opts.TelegramWebhookSecret == "" || !opts.Telegram.HasChatAllowlist() || !opts.Telegram.OwnerConfigured() {
		refuse("scout callbacks not configured", "")
		return
	}
	if cq.Message == nil {
		refuse("no message", "")
		return
	}
	chatType := cq.Message.Chat.Type
	if !opts.Telegram.CommandChatAllowed(cq.Message.Chat.ID) {
		refuse("chat not allowlisted", chatType)
		return
	}
	if !opts.Telegram.OwnerUserAllowed(cq.From.ID) {
		refuse("user not owner", chatType)
		return
	}

	n, ok := scoutspike.ParseCallbackData(cq.Data)
	if !ok {
		refuse("unrecognised callback data", chatType)
		// Stop the client spinner; create nothing.
		answerCallback(ctx, opts, cq.ID, "")
		return
	}
	if !opts.ScoutSpikes.Enabled() {
		refuse("scout spikes disabled", chatType)
		answerCallback(ctx, opts, cq.ID, "")
		return
	}

	msg := cq.Message
	if msg.Date == 0 || msg.ReplyMarkup == nil {
		refuse("message unavailable", chatType)
		answerCallback(ctx, opts, cq.ID, "Failed: message unavailable")
		return
	}

	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := opts.ScoutSpikes.Create(cctx, *msg.ReplyMarkup, n)
	if err != nil {
		reason := "create failed"
		switch {
		case errors.Is(err, scoutspike.ErrDraftNotFound),
			errors.Is(err, scoutspike.ErrTargetNotAllowed),
			errors.Is(err, scoutspike.ErrDraftRejected),
			errors.Is(err, scoutspike.ErrRepoNotAccessible),
			errors.Is(err, scoutspike.ErrSearchFailed),
			errors.Is(err, scoutspike.ErrCreateFailed):
			reason = err.Error()
		}
		slog.Warn("scout spike create failed", "reason", reason)
		answerCallback(ctx, opts, cq.ID, "Failed: "+reason)
		return
	}

	slog.Info("scout spike created", "repo", res.Repo, "number", res.Number, "existed", res.Existed)
	text := fmt.Sprintf("Created %s#%d", res.Repo, res.Number)
	if res.Existed {
		text = fmt.Sprintf("Already exists: %s#%d", res.Repo, res.Number)
	}
	if err := opts.Telegram.AnswerCallbackQuery(ctx, cq.ID, text); err != nil {
		slog.Warn("scout spike answer failed", "error", err)
	}

	kb := make([][]notify.InlineKeyboardButton, len(msg.ReplyMarkup.InlineKeyboard))
	copy(kb, msg.ReplyMarkup.InlineKeyboard)
	if res.Row >= 0 && res.Row < len(kb) {
		kb[res.Row] = []notify.InlineKeyboardButton{{Text: fmt.Sprintf("#%d ->", res.Number), URL: res.HTMLURL}}
	}
	if err := opts.Telegram.EditMessageReplyMarkup(ctx, msg.Chat.ID, msg.MessageID, notify.InlineKeyboardMarkup{InlineKeyboard: kb}); err != nil {
		slog.Warn("scout spike keyboard edit failed", "error", err)
	}
}
