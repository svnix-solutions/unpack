package alert

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// sendTimeout is how long one attempt to send a notification may take.
	sendTimeout = 15 * time.Second
	// retryFor is how long a notification is retried before it's given up.
	retryFor = time.Hour
	// firstRetry and maxRetry bound the wait between attempts, which doubles each time.
	firstRetry = 10 * time.Second
	maxRetry   = 10 * time.Minute
)

// message is a notification as the channels send it.
type message struct {
	// Event is firing, escalated, resolved or test.
	Event   string
	Cluster string
	Alert   *pb.Alert
}

func newMessage(cluster string, a *pb.Alert, kind pb.AlertNotification_Kind) message {
	ev := "firing"
	switch kind {
	case pb.AlertNotification_NOTIFY_ESCALATED:
		ev = "escalated"
	case pb.AlertNotification_NOTIFY_RESOLVED:
		ev = "resolved"
	}
	return message{Event: ev, Cluster: cluster, Alert: a}
}

func testMessage(cluster, machineName string, now time.Time) message {
	return message{Event: "test", Cluster: cluster, Alert: &pb.Alert{
		Id: "test", Rule: "test", Severity: pb.AlertSeverity_ALERT_WARNING, State: pb.Alert_ALERT_EVENT,
		Summary:     "Test notification from Unpack, sent by machine " + machineName,
		MachineName: machineName, Started: timestamppb.New(now),
	}}
}

// headline is the message in one line.
func (m message) headline() string {
	var b strings.Builder
	if m.Cluster != "" {
		b.WriteString("[" + m.Cluster + "] ")
	}
	switch m.Event {
	case "resolved":
		b.WriteString("Resolved: ")
	case "escalated":
		b.WriteString("Now critical: ")
	case "test":
	default:
		if m.Alert.Severity == pb.AlertSeverity_ALERT_CRITICAL {
			b.WriteString("Critical: ")
		} else {
			b.WriteString("Warning: ")
		}
	}
	b.WriteString(m.Alert.Summary)
	return b.String()
}

// fact is one of an alert's details, such as Machine: node-1.
type fact struct{ name, value string }

// details are the alert's facts, one per line.
func (m message) details() []string {
	var lines []string
	for _, f := range m.facts() {
		lines = append(lines, f.name+": "+f.value)
	}
	return lines
}

// facts are the alert's details that have a value.
func (m message) facts() []fact {
	a := m.Alert
	var out []fact
	add := func(k, v string) {
		if v != "" {
			out = append(out, fact{k, v})
		}
	}
	add("Cluster", m.Cluster)
	add("Severity", severityName(a.Severity))
	add("Machine", a.MachineName)
	add("Service", a.Service)
	add("Container", a.Container)
	add("Filesystem", a.Filesystem)
	if a.Started != nil {
		add("Started", a.Started.AsTime().UTC().Format(time.RFC3339))
	}
	if a.Resolved != nil {
		add("Resolved", a.Resolved.AsTime().UTC().Format(time.RFC3339))
	}
	add("Alert", a.Id)
	return out
}

func severityName(s pb.AlertSeverity) string {
	if s == pb.AlertSeverity_ALERT_CRITICAL {
		return "critical"
	}
	return "warning"
}

// sender delivers messages to a channel.
type sender struct {
	http *http.Client
	// dial opens SMTP connections, replaced in tests.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

func newSender() *sender {
	d := &net.Dialer{Timeout: sendTimeout}
	return &sender{http: &http.Client{Timeout: sendTimeout}, dial: d.DialContext}
}

func (s *sender) send(ctx context.Context, ch *pb.AlertChannel, m message) error {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	switch cfg := ch.Config.(type) {
	case *pb.AlertChannel_Webhook:
		body, err := json.Marshal(webhookPayload(m))
		if err != nil {
			return err
		}
		headers := map[string]string{"X-Unpack-Event": m.Event}
		if cfg.Webhook.Secret != "" {
			headers["X-Unpack-Signature"] = Sign(cfg.Webhook.Secret, body)
		}
		return s.post(ctx, cfg.Webhook.Url, body, headers)
	case *pb.AlertChannel_Slack:
		body, err := json.Marshal(slackPayload(m))
		if err != nil {
			return err
		}
		return s.post(ctx, cfg.Slack.Url, body, nil)
	case *pb.AlertChannel_Email:
		return s.email(ctx, cfg.Email, m)
	case *pb.AlertChannel_Discord:
		return s.postJSON(ctx, cfg.Discord.Url, discordPayload(m))
	case *pb.AlertChannel_Teams:
		return s.postJSON(ctx, cfg.Teams.Url, teamsPayload(m))
	case *pb.AlertChannel_Telegram:
		return s.postJSON(ctx, telegramURL(cfg.Telegram), telegramPayload(cfg.Telegram.ChatId, m))
	}
	return errors.New("the channel has no settings")
}

// Sign is the X-Unpack-Signature header of a webhook body: "sha256=" and the hex HMAC-SHA256 of the body.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func (s *sender) postJSON(ctx context.Context, target string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return s.post(ctx, target, body, nil)
}

// post sends a body. Its errors never contain the URL: the URLs of Slack, Discord and Teams webhooks are their
// secrets, and a Telegram bot's token is in its URL, while the errors are stored on alerts that everyone can see.
func (s *sender) post(ctx context.Context, target string, body []byte, headers map[string]string) error {
	host := "the server"
	if u, err := url.Parse(target); err == nil && u.Host != "" {
		host = u.Host
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return errors.New("the channel's URL isn't valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "unpackd")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("sending to %s: %w", host, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		if msg := responseError(b); msg != "" {
			return fmt.Errorf("%s answered %s: %s", host, resp.Status, msg)
		}
		return fmt.Errorf("%s answered %s", host, resp.Status)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return nil
}

// responseError is what a failed request's body says: the description of a JSON error such as Telegram's and
// Discord's, or the start of the text.
func responseError(body []byte) string {
	var j struct {
		Description string `json:"description"`
		Message     string `json:"message"`
	}
	if json.Unmarshal(body, &j) == nil {
		if j.Description != "" {
			return j.Description
		}
		if j.Message != "" {
			return j.Message
		}
	}
	msg := strings.TrimSpace(string(body))
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	return msg
}

// WebhookAlert is an alert in a webhook's JSON body.
type WebhookAlert struct {
	ID         string     `json:"id"`
	Rule       string     `json:"rule"`
	Severity   string     `json:"severity"`
	State      string     `json:"state"`
	Summary    string     `json:"summary"`
	Machine    string     `json:"machine,omitempty"`
	Service    string     `json:"service,omitempty"`
	Container  string     `json:"container,omitempty"`
	Filesystem string     `json:"filesystem,omitempty"`
	Started    time.Time  `json:"started"`
	Resolved   *time.Time `json:"resolved,omitempty"`
}

// WebhookPayload is a webhook's JSON body.
type WebhookPayload struct {
	// Event is firing, escalated, resolved or test.
	Event   string       `json:"event"`
	Cluster string       `json:"cluster,omitempty"`
	Text    string       `json:"text"`
	Alert   WebhookAlert `json:"alert"`
}

func webhookPayload(m message) WebhookPayload {
	a := m.Alert
	state := "firing"
	switch a.State {
	case pb.Alert_ALERT_RESOLVED:
		state = "resolved"
	case pb.Alert_ALERT_EVENT:
		state = "event"
	}
	w := WebhookAlert{
		ID: a.Id, Rule: a.Rule, Severity: severityName(a.Severity), State: state, Summary: a.Summary,
		Machine: a.MachineName, Service: a.Service, Container: a.Container, Filesystem: a.Filesystem,
	}
	if a.Started != nil {
		w.Started = a.Started.AsTime().UTC()
	}
	if a.Resolved != nil {
		t := a.Resolved.AsTime().UTC()
		w.Resolved = &t
	}
	return WebhookPayload{Event: m.Event, Cluster: m.Cluster, Text: m.headline(), Alert: w}
}

func slackPayload(m message) map[string]any {
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	return map[string]any{
		// The text is the fallback for notifications and clients without blocks.
		"text": escape(m.headline()),
		"blocks": []any{
			map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": "*" + escape(m.headline()) + "*"}},
			map[string]any{"type": "context", "elements": []any{
				map[string]any{"type": "mrkdwn", "text": escape(strings.Join(m.details(), " · "))},
			}},
		},
	}
}

func (s *sender) email(ctx context.Context, e *pb.EmailChannel, m message) error {
	port := int(e.Port)
	if port == 0 {
		port = 587
		if e.Security == pb.EmailChannel_EMAIL_TLS {
			port = 465
		}
	}
	addr := net.JoinHostPort(e.Host, strconv.Itoa(port))
	conn, err := s.dial(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	tlsConfig := &tls.Config{ServerName: e.Host, MinVersion: tls.VersionTLS12}
	if e.Security == pb.EmailChannel_EMAIL_TLS {
		conn = tls.Client(conn, tlsConfig)
	}
	c, err := smtp.NewClient(conn, e.Host)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if err = c.Hello("unpackd"); err != nil {
		return err
	}
	if e.Security == pb.EmailChannel_EMAIL_STARTTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("the SMTP server doesn't offer STARTTLS: choose TLS or no encryption")
		}
		if err = c.StartTLS(tlsConfig); err != nil {
			return fmt.Errorf("STARTTLS: %w", err)
		}
	}
	if e.Username != "" {
		// net/smtp only sends PLAIN credentials over TLS, or to localhost.
		if err = c.Auth(smtp.PlainAuth("", e.Username, e.Password, e.Host)); err != nil {
			return fmt.Errorf("SMTP login: %w", err)
		}
	}
	from, err := mail.ParseAddress(e.From)
	if err != nil {
		return err
	}
	if err = c.Mail(from.Address); err != nil {
		return err
	}
	var to []string
	for _, t := range e.To {
		a, err := mail.ParseAddress(t)
		if err != nil {
			return err
		}
		if err = c.Rcpt(a.Address); err != nil {
			return fmt.Errorf("recipient %s: %w", a.Address, err)
		}
		to = append(to, a.String())
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err = w.Write(emailBody(from.String(), to, m, time.Now())); err != nil {
		return err
	}
	if err = w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

func emailBody(from string, to []string, m message, now time.Time) []byte {
	var b bytes.Buffer
	header := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	header("From", from)
	header("To", strings.Join(to, ", "))
	header("Subject", mime.QEncoding.Encode("utf-8", m.headline()))
	header("Date", now.Format(time.RFC1123Z))
	header("MIME-Version", "1.0")
	header("Content-Type", "text/plain; charset=utf-8")
	header("Content-Transfer-Encoding", "8bit")
	header("X-Unpack-Event", m.Event)
	b.WriteString("\r\n")
	b.WriteString(m.Alert.Summary + "\r\n\r\n")
	for _, l := range m.details() {
		b.WriteString(l + "\r\n")
	}
	return b.Bytes()
}

// retryAfter is how long to wait before the next attempt, after attempts failed ones.
func retryAfter(attempts int32) time.Duration {
	d := firstRetry
	for i := int32(1); i < attempts && d < maxRetry; i++ {
		d *= 2
	}
	return min(d, maxRetry)
}

// cut shortens s to at most n runes, ending in an ellipsis if it was longer.
func cut(s string, n int) string {
	r := []rune(s)
	switch {
	case len(r) <= n:
		return s
	case n < 1:
		return ""
	}
	return string(r[:n-1]) + "…"
}

// Colours of the Discord embed's edge, by what the message says.
const (
	colorCritical = 0xDC2626
	colorWarning  = 0xF59E0B
	colorResolved = 0x16A34A
	colorTest     = 0x2563EB
)

func (m message) color() int {
	switch {
	case m.Event == "resolved":
		return colorResolved
	case m.Event == "test":
		return colorTest
	case m.Alert.Severity == pb.AlertSeverity_ALERT_CRITICAL:
		return colorCritical
	}
	return colorWarning
}

// discordPayload is a Discord webhook's body: one embed with the headline as its title and the facts as fields.
// Mentions are turned off, so an alert's text can't ping anyone.
func discordPayload(m message) map[string]any {
	fields := []any{}
	for _, f := range m.facts() {
		fields = append(fields, map[string]any{"name": f.name, "value": cut(f.value, 1024), "inline": true})
	}
	embed := map[string]any{"title": cut(m.headline(), 256), "color": m.color(), "fields": fields}
	if a := m.Alert; a.Started != nil {
		embed["timestamp"] = a.Started.AsTime().UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"username":         "Unpack",
		"embeds":           []any{embed},
		"allowed_mentions": map[string]any{"parse": []any{}},
	}
}

// teamsPayload is a Teams workflow webhook's body: a message with one Adaptive Card, the headline and a fact set.
func teamsPayload(m message) map[string]any {
	color := "Warning"
	switch {
	case m.Event == "resolved":
		color = "Good"
	case m.Event == "test":
		color = "Accent"
	case m.Alert.Severity == pb.AlertSeverity_ALERT_CRITICAL:
		color = "Attention"
	}
	facts := []any{}
	for _, f := range m.facts() {
		facts = append(facts, map[string]any{"title": f.name, "value": f.value})
	}
	return map[string]any{
		"type": "message",
		"attachments": []any{map[string]any{
			"contentType": "application/vnd.microsoft.card.adaptive",
			"contentUrl":  nil,
			"content": map[string]any{
				"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
				"type":    "AdaptiveCard",
				"version": "1.4",
				"body": []any{
					map[string]any{"type": "TextBlock", "text": m.headline(), "weight": "Bolder", "size": "Medium",
						"color": color, "wrap": true},
					map[string]any{"type": "FactSet", "facts": facts},
				},
			},
		}},
	}
}

// telegramAPI is the Bot API server a Telegram channel uses unless it names its own.
const telegramAPI = "https://api.telegram.org"

func telegramURL(t *pb.TelegramChannel) string {
	base := t.ApiUrl
	if base == "" {
		base = telegramAPI
	}
	return strings.TrimRight(base, "/") + "/bot" + t.BotToken + "/sendMessage"
}

// telegramMax is the longest message the Bot API takes, in characters after its HTML is parsed.
const telegramMax = 4096

// telegramPayload is a sendMessage request: the headline in bold and the facts below, as HTML.
func telegramPayload(chatID string, m message) map[string]any {
	// The limit counts the text without its markup, so the plain text is cut: the headline first, then the facts.
	head := cut(m.headline(), 1024)
	facts := cut(strings.Join(m.details(), "\n"), telegramMax-len([]rune(head))-1)
	text := "<b>" + html.EscapeString(head) + "</b>\n" + html.EscapeString(facts)
	return map[string]any{
		"chat_id":                  chatID,
		"text":                     text,
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
	}
}
