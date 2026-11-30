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

package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/mctlhq/mctl-agent/internal/ticket"
)

// Telegram handles sending and receiving Telegram messages.
type Telegram struct {
	botToken      string
	chatID        string            // global default fallback
	tenantChatIDs map[string]string // per-tenant routing (admins/labs/ovk → chat_id)
	httpClient    *http.Client
	apiBase       string
	ownerUserID   int64 // Telegram user id allowed to press scout callbacks; 0 = none

	// pending holds the header of a ticket announced with HoldNewTicket and
	// not yet sent, keyed by ticket ID. The next message about that ticket
	// carries it, so an incident is one message instead of a "new ticket"
	// line followed seconds later by its diagnosis.
	mu      sync.Mutex
	pending map[string]string
}

// NewTelegram creates a new Telegram notifier.
//
// chatID is the global default — used when a notification has no tenant
// context (SendText, SendStatus, SendDailyDigest) or when tenantChatIDs
// has no entry for the ticket's tenant. Pass nil/empty tenantChatIDs to
// preserve the previous single-chat behaviour.
func NewTelegram(botToken, chatID string, tenantChatIDs map[string]string) *Telegram {
	return &Telegram{
		botToken:      botToken,
		chatID:        chatID,
		tenantChatIDs: tenantChatIDs,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
		apiBase: "https://api.telegram.org",
		pending: map[string]string{},
	}
}

// WithAPIBase points the notifier at another Bot API root. Tests use it to
// read what would have been sent.
func (tg *Telegram) WithAPIBase(base string) *Telegram {
	tg.apiBase = strings.TrimRight(base, "/")
	return tg
}

// chatIDFor returns the chat ID to use for a notification originating from
// the given tenant. Falls back to the global default chatID when there's
// no per-tenant override (preserves previous behaviour for unconfigured
// tenants and for empty/unknown tenant strings).
func (tg *Telegram) chatIDFor(tenant string) string {
	if tenant != "" && len(tg.tenantChatIDs) > 0 {
		if id, ok := tg.tenantChatIDs[tenant]; ok && id != "" {
			return id
		}
	}
	return tg.chatID
}

// TelegramCommand represents a parsed inbound Telegram command.
type TelegramCommand struct {
	Command  string // approve, reject, ignore, status, pause, resume, ticket
	TicketID string
	Reason   string
}

// ticketHeader is the "new ticket" line: what fired, where, and the alert's
// own summary.
func ticketHeader(t *ticket.Ticket) string {
	return fmt.Sprintf("%s %s in %s/%s [%s]\n%s",
		severityIcon(t.Severity), t.Type, t.Tenant, t.Service, t.Severity,
		escapeHTML(t.Summary))
}

// SendNewTicket notifies about a new ticket.
func (tg *Telegram) SendNewTicket(t *ticket.Ticket) error {
	msg := fmt.Sprintf("%s\nID: <code>%s</code>", ticketHeader(t), t.ID[:8])
	return tg.doSendTo(tg.chatIDFor(t.Tenant), msg)
}

// HoldNewTicket records the ticket's header instead of sending it: the next
// Send* about the same ticket leads with it. The caller must pair it with
// FlushNewTicket, which sends the header alone if nothing carried it, so a
// header is never held past the ticket's processing.
func (tg *Telegram) HoldNewTicket(t *ticket.Ticket) {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	if tg.pending == nil {
		tg.pending = map[string]string{}
	}
	tg.pending[t.ID] = ticketHeader(t)
}

// FlushNewTicket sends a held header that no later message carried, as the
// plain new-ticket notification. A ticket whose processing stopped early is
// still announced.
func (tg *Telegram) FlushNewTicket(t *ticket.Ticket) error {
	if _, ok := tg.takeHeader(t.ID); !ok {
		return nil
	}
	return tg.SendNewTicket(t)
}

// DropNewTicket discards a held header unsent, for a ticket that turned out to
// have nothing to report.
func (tg *Telegram) DropNewTicket(t *ticket.Ticket) {
	tg.takeHeader(t.ID)
}

func (tg *Telegram) takeHeader(id string) (string, bool) {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	h, ok := tg.pending[id]
	delete(tg.pending, id)
	return h, ok
}

// sendWithHeader sends msg about t, led by the ticket's held header if there
// is one. A send that fails puts the header back, so the deferred flush still
// announces the ticket: the call sites discard these errors.
func (tg *Telegram) sendWithHeader(t *ticket.Ticket, msg string) error {
	h, held := tg.takeHeader(t.ID)
	if held {
		msg = h + "\n\n" + msg
	}
	err := tg.doSendTo(tg.chatIDFor(t.Tenant), msg)
	if err != nil && held {
		tg.mu.Lock()
		if _, again := tg.pending[t.ID]; !again {
			tg.pending[t.ID] = h
		}
		tg.mu.Unlock()
	}
	return err
}

// SendDiagnosis notifies about a completed diagnosis.
func (tg *Telegram) SendDiagnosis(t *ticket.Ticket, diagnosis, confidence, action string) error {
	confIcon := confidenceIcon(confidence)
	msg := fmt.Sprintf(`🔍 %s/%s — %s %s
%s
%s
ID: <code>%s</code>`,
		t.Tenant, t.Service, confIcon, confidence,
		escapeHTML(diagnosis), action, t.ID[:8])

	return tg.sendWithHeader(t, msg)
}

// SendPRCreated notifies about a PR being created.
func (tg *Telegram) SendPRCreated(t *ticket.Ticket, prURL, summary string) error {
	msg := fmt.Sprintf(`🔧 %s/%s — fix PR
%s
%s

<code>/approve %s</code> | <code>/reject %s reason</code>`,
		t.Tenant, t.Service, escapeHTML(summary), prURL, t.ID[:8], t.ID[:8])

	return tg.sendWithHeader(t, msg)
}

// SendPRAutoMerged notifies that a PR was auto-merged (informational, no action needed).
func (tg *Telegram) SendPRAutoMerged(t *ticket.Ticket, prURL, summary string) error {
	msg := fmt.Sprintf("✅ AUTO-MERGED %s/%s\n%s\n%s\nID: <code>%s</code>",
		t.Tenant, t.Service, escapeHTML(summary), prURL, t.ID[:8])
	return tg.sendWithHeader(t, msg)
}

// SendPRNeedsReview notifies that a PR needs human review, tagging the escalation contact.
func (tg *Telegram) SendPRNeedsReview(t *ticket.Ticket, prURL, summary, escalationTag, reason string) error {
	msg := fmt.Sprintf("⚠️ REVIEW NEEDED %s/%s %s\n%s\n%s",
		t.Tenant, t.Service, escalationTag, escapeHTML(summary), prURL)
	if reason != "" {
		msg += "\n" + escapeHTML(reason)
	}
	msg += fmt.Sprintf("\n\n<code>/approve %s</code> | <code>/reject %s reason</code>", t.ID[:8], t.ID[:8])
	return tg.sendWithHeader(t, msg)
}

// SendStatus sends a summary of open tickets.
func (tg *Telegram) SendStatus(tickets []*ticket.Ticket) error {
	if len(tickets) == 0 {
		return tg.sendMessage("✅ No open tickets")
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "📋 <b>Open Tickets (%d)</b>\n\n", len(tickets))
	for _, t := range tickets {
		icon := severityIcon(t.Severity)
		fmt.Fprintf(&sb, "%s <code>%s</code> %s/%s — %s [%s]\n",
			icon, t.ID[:8], t.Tenant, t.Service, t.Type, t.Status)
	}

	return tg.sendMessage(sb.String())
}

// SendTicketDetail sends full ticket detail.
func (tg *Telegram) SendTicketDetail(t *ticket.Ticket) error {
	var sb strings.Builder
	fmt.Fprintf(&sb, "📝 <b>Ticket %s</b>\n\n", t.ID[:8])
	fmt.Fprintf(&sb, "<b>Type:</b> %s\n", t.Type)
	fmt.Fprintf(&sb, "<b>Service:</b> %s/%s\n", t.Tenant, t.Service)
	fmt.Fprintf(&sb, "<b>Severity:</b> %s\n", t.Severity)
	fmt.Fprintf(&sb, "<b>Status:</b> %s\n", t.Status)
	fmt.Fprintf(&sb, "<b>Summary:</b> %s\n", escapeHTML(t.Summary))
	if t.Analysis != "" {
		fmt.Fprintf(&sb, "<b>Analysis:</b> %s\n", escapeHTML(t.Analysis))
	}
	if t.Confidence != "" {
		fmt.Fprintf(&sb, "<b>Confidence:</b> %s\n", t.Confidence)
	}
	if t.PRURL != "" {
		fmt.Fprintf(&sb, "<b>PR:</b> %s\n", t.PRURL)
	}
	fmt.Fprintf(&sb, "<b>Created:</b> %s\n", t.CreatedAt.Format(time.RFC3339))

	return tg.doSendTo(tg.chatIDFor(t.Tenant), sb.String())
}

// DigestSource says what asked for a digest, so that a reply to /digest is not
// read as the scheduled one.
type DigestSource string

const (
	DigestScheduled DigestSource = "scheduled"
	DigestOnDemand  DigestSource = "on demand"
)

// DigestWindow is how far back from asOf the digest counters look.
const DigestWindow = 24 * time.Hour

const digestTimeLayout = "2006-01-02 15:04 UTC"

// DigestCount turns a counter read into a digest value. A failed read yields
// nil, which renders as "unknown" so it cannot pass for an observed zero.
func DigestCount(n int, err error) *int {
	if err != nil {
		slog.Warn("daily digest: counter read failed", "error", err)
		return nil
	}
	return &n
}

func digestValue(n *int) string {
	if n == nil {
		return "unknown"
	}
	return strconv.Itoa(*n)
}

// SendDailyDigest sends a summary of ticket and PR activity. asOf is the
// instant the snapshot was taken; the counters cover DigestWindow up to it.
// A nil counter means it could not be read.
func (tg *Telegram) SendDailyDigest(asOf time.Time, source DigestSource, open []*ticket.Ticket, resolved, prsMerged *int) error {
	asOf = asOf.UTC()
	since := asOf.Add(-DigestWindow).Format(digestTimeLayout)

	var sb strings.Builder
	fmt.Fprintf(&sb, "<b>Daily Digest — %s</b> (%s)\n\n", asOf.Format(digestTimeLayout), source)
	fmt.Fprintf(&sb, "Open incidents: <b>%d</b>\n", len(open))
	fmt.Fprintf(&sb, "Resolved (since %s): <b>%s</b>\n", since, digestValue(resolved))
	fmt.Fprintf(&sb, "PRs merged (since %s): <b>%s</b>\n", since, digestValue(prsMerged))

	critical := 0
	for _, t := range open {
		if t.Severity == ticket.SeverityCritical {
			critical++
		}
	}
	if critical > 0 {
		fmt.Fprintf(&sb, "Critical: <b>%d</b>\n", critical)
	}

	if len(open) > 0 {
		fmt.Fprintf(&sb, "\n<b>Active:</b>\n")
		for _, t := range open {
			icon := severityIcon(t.Severity)
			fmt.Fprintf(&sb, "%s <code>%s</code> %s/%s — %s\n",
				icon, t.ID[:8], t.Tenant, t.Service, t.Type)
		}
	} else {
		fmt.Fprintf(&sb, "\nAll clear — no open incidents.")
	}

	return tg.sendMessage(sb.String())
}

// SendText sends a plain text message.
func (tg *Telegram) SendText(text string) error {
	return tg.sendMessage(escapeHTML(text))
}

// ParseCommand parses an inbound Telegram message into a command.
func ParseCommand(text string) *TelegramCommand {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return nil
	}

	parts := strings.Fields(text)
	if len(parts) == 0 {
		return nil
	}

	cmd := strings.TrimPrefix(parts[0], "/")
	// Strip bot mention (e.g., /status@mybot).
	if idx := strings.Index(cmd, "@"); idx >= 0 {
		cmd = cmd[:idx]
	}

	switch cmd {
	case "approve":
		if len(parts) < 2 {
			return nil
		}
		return &TelegramCommand{Command: "approve", TicketID: parts[1]}
	case "reject":
		if len(parts) < 2 {
			return nil
		}
		reason := "rejected via Telegram"
		if len(parts) > 2 {
			reason = strings.Join(parts[2:], " ")
		}
		return &TelegramCommand{Command: "reject", TicketID: parts[1], Reason: reason}
	case "ignore":
		if len(parts) < 2 {
			return nil
		}
		return &TelegramCommand{Command: "ignore", TicketID: parts[1]}
	case "status":
		return &TelegramCommand{Command: "status"}
	case "digest":
		return &TelegramCommand{Command: "digest"}
	case "pause":
		return &TelegramCommand{Command: "pause"}
	case "resume":
		return &TelegramCommand{Command: "resume"}
	case "ticket":
		if len(parts) < 2 {
			return nil
		}
		return &TelegramCommand{Command: "ticket", TicketID: parts[1]}
	default:
		return nil
	}
}

// TelegramUpdate is the Telegram Bot API update structure.
type TelegramUpdate struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		Text string `json:"text"`
		// Date is the message time as Unix seconds, set by Telegram.
		Date int64 `json:"date"`
		From *struct {
			ID int64 `json:"id"`
		} `json:"from"`
		Chat struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
		} `json:"chat"`
		Entities []TelegramMessageEntity `json:"entities"`
	} `json:"message"`
	CallbackQuery *TelegramCallbackQuery `json:"callback_query"`
}

// TelegramCallbackQuery is an inline-keyboard button press. Message is the
// bot's own message the button sits on; Date == 0 marks an inaccessible one.
type TelegramCallbackQuery struct {
	ID   string `json:"id"`
	From struct {
		ID int64 `json:"id"`
	} `json:"from"`
	Data    string                   `json:"data"`
	Message *TelegramCallbackMessage `json:"message"`
}

// TelegramCallbackMessage is the message a callback query was pressed on.
type TelegramCallbackMessage struct {
	MessageID int64 `json:"message_id"`
	Date      int64 `json:"date"`
	Chat      struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
	ReplyMarkup *InlineKeyboardMarkup `json:"reply_markup"`
}

// InlineKeyboardMarkup is a Bot API inline keyboard.
type InlineKeyboardMarkup struct {
	InlineKeyboard [][]InlineKeyboardButton `json:"inline_keyboard"`
}

// InlineKeyboardButton is one inline keyboard button.
type InlineKeyboardButton struct {
	Text         string `json:"text"`
	URL          string `json:"url,omitempty"`
	CallbackData string `json:"callback_data,omitempty"`
}

// WithOwnerUserID sets the Telegram user id allowed to press scout callbacks.
func (tg *Telegram) WithOwnerUserID(id int64) *Telegram {
	tg.ownerUserID = id
	return tg
}

// OwnerUserAllowed reports whether userID is the configured owner. There is
// no open mode: an unset owner allows nobody.
func (tg *Telegram) OwnerUserAllowed(userID int64) bool {
	return tg != nil && tg.ownerUserID != 0 && userID == tg.ownerUserID
}

// OwnerConfigured reports whether an owner user id is set.
func (tg *Telegram) OwnerConfigured() bool {
	return tg != nil && tg.ownerUserID != 0
}

// callAPI posts a JSON payload to a Bot API method. It is a no-op without a
// bot token. Errors never contain the token or the response body.
func (tg *Telegram) callAPI(ctx context.Context, method string, payload any) error {
	if tg == nil || tg.botToken == "" {
		return nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("telegram %s: marshal: %w", method, err)
	}
	resp, err := tg.post(ctx, method, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram %s returned %d", method, resp.StatusCode)
	}
	return nil
}

// AnswerCallbackQuery answers a callback query; empty text just stops the
// client spinner.
func (tg *Telegram) AnswerCallbackQuery(ctx context.Context, id, text string) error {
	if r := []rune(text); len(r) > 200 {
		text = string(r[:200])
	}
	return tg.callAPI(ctx, "answerCallbackQuery", map[string]any{
		"callback_query_id": id,
		"text":              text,
	})
}

// EditMessageReplyMarkup replaces the inline keyboard of a message.
func (tg *Telegram) EditMessageReplyMarkup(ctx context.Context, chatID, messageID int64, markup InlineKeyboardMarkup) error {
	return tg.callAPI(ctx, "editMessageReplyMarkup", map[string]any{
		"chat_id":      chatID,
		"message_id":   messageID,
		"reply_markup": markup,
	})
}

// TelegramMessageEntity is one entity of a message. Offset and Length are
// counted in UTF-16 code units, as the Bot API defines them.
type TelegramMessageEntity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
}

// IsPrivateChat reports whether the update carries a message from a
// one-to-one chat with the bot.
func IsPrivateChat(update TelegramUpdate) bool {
	return update.Message != nil && update.Message.Chat.Type == "private"
}

// IsStartCommand reports whether the message is the /start bot command:
// its first entity is a bot_command at offset 0 whose text, with any
// "@botname" suffix removed, equals /start ignoring case. Trailing
// arguments ("/start onboarding") do not matter; "/startx" and plain text
// that merely begins with "/start" but carries no bot_command entity do not
// match. Any "@suffix" is stripped without comparing it to this bot's
// username, which notify.Telegram does not know: "/start@SomeOtherBot" typed
// into the DM with this bot is accepted as a /start too. That is harmless
// because only private chats are acted on, so the sender is already talking
// to this bot one-to-one.
func IsStartCommand(update TelegramUpdate) bool {
	m := update.Message
	if m == nil || len(m.Entities) == 0 {
		return false
	}
	e := m.Entities[0]
	if e.Type != "bot_command" || e.Offset != 0 || e.Length <= 0 {
		return false
	}
	units := utf16.Encode([]rune(m.Text))
	if e.Length > len(units) {
		return false
	}
	token := string(utf16.Decode(units[:e.Length]))
	if at := strings.IndexByte(token, '@'); at >= 0 {
		token = token[:at]
	}
	return strings.EqualFold(token, "/start")
}

// HasChatAllowlist reports whether at least one chat ID is configured.
// When false, CommandChatAllowed runs in open mode — acceptable for local
// development only, so callers running with production auth enabled must
// refuse commands instead of trusting the open mode.
func (tg *Telegram) HasChatAllowlist() bool {
	return tg != nil && (tg.chatID != "" || len(tg.tenantChatIDs) > 0)
}

// CommandChatAllowed reports whether inbound bot commands from this chat
// should be executed. An unconfigured notifier (no chat IDs) allows all
// chats so unit tests keep working; production always sets TELEGRAM_CHAT_ID.
func (tg *Telegram) CommandChatAllowed(chatID int64) bool {
	if tg == nil {
		return false
	}
	if !tg.HasChatAllowlist() {
		return true
	}
	got := strconv.FormatInt(chatID, 10)
	if tg.chatID != "" && got == tg.chatID {
		return true
	}
	for _, id := range tg.tenantChatIDs {
		if id == got {
			return true
		}
	}
	return false
}

// CommandScope reports which tickets an allowlisted chat may act on. The
// global operator chat (TELEGRAM_CHAT_ID) is unscoped and returns
// operator=true. A chat configured only as a tenant chat returns that
// tenant's name and operator=false: its commands must be confined to that
// tenant's tickets.
//
// A chat that is not allowlisted, or a chat id listed for more than one
// tenant, returns operator=false with an empty tenant. Callers must treat
// that as "no access", never as "all tenants".
//
// An unconfigured notifier (no allowlist at all) is the open local-dev mode
// that CommandChatAllowed already permits; it is treated as operator so unit
// tests keep their behaviour. Production refuses commands before this point
// unless an allowlist is set.
func (tg *Telegram) CommandScope(chatID int64) (tenant string, operator bool) {
	if tg == nil {
		return "", false
	}
	if !tg.HasChatAllowlist() {
		return "", true
	}
	got := strconv.FormatInt(chatID, 10)
	if tg.chatID != "" && got == tg.chatID {
		return "", true
	}
	match := ""
	for name, id := range tg.tenantChatIDs {
		if id != got {
			continue
		}
		if match != "" {
			// One chat serving two tenants has no single scope; refuse
			// rather than pick one by map order.
			return "", false
		}
		match = name
	}
	return match, false
}

// SetWebhook registers the public Telegram webhook. secret_token is the
// value Telegram will send back as X-Telegram-Bot-Api-Secret-Token.
func (tg *Telegram) SetWebhook(ctx context.Context, publicBaseURL, secretToken string) error {
	if tg == nil || tg.botToken == "" || strings.TrimSpace(publicBaseURL) == "" {
		return nil
	}
	payload := map[string]string{
		"url": strings.TrimRight(publicBaseURL, "/") + "/api/v1/telegram",
	}
	if secretToken != "" {
		payload["secret_token"] = secretToken
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("telegram setWebhook: encode: %w", err)
	}
	resp, err := tg.post(ctx, "setWebhook", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return tg.statusError("setWebhook", resp)
	}
	return nil
}

func (tg *Telegram) sendMessage(text string) error {
	return tg.doSend(text)
}

// doSend posts to the global default chat. Use doSendTo when the
// notification has tenant context — that variant routes per tenant.
func (tg *Telegram) doSend(text string) error {
	return tg.doSendTo(tg.chatID, text)
}

// doSendTo posts to a specific chat. The empty-config short-circuit treats
// missing botToken or missing chatID as a no-op (matches previous behaviour
// when the agent runs without Telegram configured).
func (tg *Telegram) doSendTo(chatID, text string) error {
	if tg.botToken == "" || chatID == "" {
		slog.Debug("telegram: skipping send (not configured)", "text_len", len(text))
		return nil
	}

	payload := map[string]any{
		"chat_id":    chatID,
		"text":       text,
		"parse_mode": "HTML",
	}
	body, _ := json.Marshal(payload)

	resp, err := tg.post(context.Background(), "sendMessage", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return tg.statusError("sendMessage", resp)
	}

	return nil
}

// post sends a JSON body to a Bot API method. It is the only place that puts
// the bot token into a URL, and every error it returns has been through
// redactErr: net/http reports transport and URL-parse failures as a
// *url.Error whose text is the full request URL, token included, and that
// text used to reach the startup log whenever setWebhook timed out.
func (tg *Telegram) post(ctx context.Context, method string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		tg.apiBase+"/bot"+tg.botToken+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, tg.redactErr(method, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := tg.httpClient.Do(req)
	if err != nil {
		return nil, tg.redactErr(method, err)
	}
	return resp, nil
}

// statusError reports a non-200 reply with at most 512 bytes of its body,
// redacted like any other error.
func (tg *Telegram) statusError(method string, resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return &redactedError{msg: tg.redact(fmt.Sprintf("telegram %s returned %d: %s", method, resp.StatusCode, b))}
}

// redactErr drops the URL from a *url.Error and scrubs the token from what is
// left, keeping the cause reachable for errors.Is (context deadline, etc.).
func (tg *Telegram) redactErr(method string, err error) error {
	cause := err
	var ue *url.Error
	if errors.As(err, &ue) {
		cause = ue.Err
	}
	return &redactedError{msg: tg.redact(fmt.Sprintf("telegram %s: %v", method, cause)), cause: cause}
}

func (tg *Telegram) redact(s string) string {
	if tg.botToken == "" {
		return s
	}
	return strings.ReplaceAll(s, tg.botToken, "<redacted>")
}

// redactedError carries a message that is safe to log. Unwrap exposes only
// the cause below the *url.Error, never the URL itself.
type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.cause }

func severityIcon(s string) string {
	switch s {
	case ticket.SeverityCritical:
		return "🔴"
	case ticket.SeverityWarning:
		return "🟡"
	default:
		return "🔵"
	}
}

func confidenceIcon(c string) string {
	switch c {
	case ticket.ConfidenceHigh:
		return "🟢"
	case ticket.ConfidenceMedium:
		return "🟡"
	default:
		return "🔴"
	}
}

func escapeHTML(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}
