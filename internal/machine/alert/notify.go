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
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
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

// details are the alert's facts, one per line.
func (m message) details() []string {
	a := m.Alert
	var lines []string
	add := func(k, v string) {
		if v != "" {
			lines = append(lines, k+": "+v)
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
	return lines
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
	}
	return errors.New("the channel has no settings")
}

// Sign is the X-Unpack-Signature header of a webhook body: "sha256=" and the hex HMAC-SHA256 of the body.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func (s *sender) post(ctx context.Context, url string, body []byte, headers map[string]string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "unpackd")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		msg := strings.TrimSpace(string(b))
		if msg != "" {
			return fmt.Errorf("the server answered %s: %s", resp.Status, msg)
		}
		return fmt.Errorf("the server answered %s", resp.Status)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return nil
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
