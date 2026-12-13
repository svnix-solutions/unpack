package alert

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const testToken = "123456:AAH-secret_token"

func diskMessage() message {
	return newMessage("prod", &pb.Alert{
		Id: "disk:m1:/", Rule: RuleDisk, Severity: pb.AlertSeverity_ALERT_CRITICAL, State: pb.Alert_ALERT_FIRING,
		Summary: "Disk / on node-1 is 96% full (limit 95%)", MachineName: "node-1", Filesystem: "/",
		Started: timestamppb.New(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)),
	}, pb.AlertNotification_NOTIFY_FIRING)
}

// The payloads match the examples in testdata, written from each service's documentation: Discord's execute
// webhook with an embed, a Teams workflow's message with an Adaptive Card, and the Bot API's sendMessage.
func TestPayloadsMatchTheExamples(t *testing.T) {
	m := diskMessage()
	for file, payload := range map[string]any{
		"discord.json":  discordPayload(m),
		"teams.json":    teamsPayload(m),
		"telegram.json": telegramPayload("-1001234567890", m),
	} {
		want, err := os.ReadFile("testdata/" + file)
		require.NoError(t, err)
		got, err := json.Marshal(payload)
		require.NoError(t, err)
		assert.JSONEq(t, string(want), string(got), file)
	}
}

func TestPayloadsByEvent(t *testing.T) {
	m := diskMessage()
	m.Event = "resolved"
	assert.Equal(t, colorResolved, discordPayload(m)["embeds"].([]any)[0].(map[string]any)["color"])
	card := teamsPayload(m)["attachments"].([]any)[0].(map[string]any)["content"].(map[string]any)
	assert.Equal(t, "Good", card["body"].([]any)[0].(map[string]any)["color"])

	// Telegram's text is HTML: an alert's own text can't add markup.
	m.Alert.Summary = "Container <b>x</b> & co"
	assert.Contains(t, telegramPayload("1", m)["text"], "Container &lt;b&gt;x&lt;/b&gt; &amp; co")

	// Long texts are cut to what each service takes.
	m.Alert.Summary = strings.Repeat("x", 5000)
	text := telegramPayload("1", m)["text"].(string)
	assert.LessOrEqual(t, len([]rune(strings.NewReplacer("<b>", "", "</b>", "").Replace(text))), telegramMax)
	assert.Contains(t, text, "Machine: node-1", "the facts are kept when the summary is long")
	assert.Len(t, []rune(discordPayload(m)["embeds"].([]any)[0].(map[string]any)["title"].(string)), 256)
}

// received is what one channel type sent.
type received struct {
	path, contentType string
	body              map[string]any
}

func channelServer(t *testing.T, status int, answer string) (*httptest.Server, *received) {
	got := &received{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.contentType = r.URL.Path, r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got.body)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func TestDiscordTeamsAndTelegramAreSent(t *testing.T) {
	s := newSender()
	ctx := context.Background()

	srv, got := channelServer(t, http.StatusNoContent, "")
	require.NoError(t, s.send(ctx, &pb.AlertChannel{Config: &pb.AlertChannel_Discord{Discord: &pb.DiscordChannel{
		Url: srv.URL + "/api/webhooks/1/abc"}}}, diskMessage()))
	assert.Equal(t, "/api/webhooks/1/abc", got.path)
	assert.Equal(t, "application/json", got.contentType)
	assert.Len(t, got.body["embeds"], 1)

	srv, got = channelServer(t, http.StatusAccepted, "")
	require.NoError(t, s.send(ctx, &pb.AlertChannel{Config: &pb.AlertChannel_Teams{Teams: &pb.TeamsChannel{
		Url: srv.URL + "/workflows/x/triggers/manual/paths/invoke?sig=abc"}}}, diskMessage()))
	assert.Equal(t, "message", got.body["type"])

	srv, got = channelServer(t, http.StatusOK, `{"ok":true,"result":{}}`)
	require.NoError(t, s.send(ctx, &pb.AlertChannel{Config: &pb.AlertChannel_Telegram{Telegram: &pb.TelegramChannel{
		BotToken: testToken, ChatId: "@ops_alerts", ApiUrl: srv.URL + "/"}}}, diskMessage()))
	assert.Equal(t, "/bot"+testToken+"/sendMessage", got.path)
	assert.Equal(t, "@ops_alerts", got.body["chat_id"])
	assert.Equal(t, "HTML", got.body["parse_mode"])

	assert.Equal(t, "https://api.telegram.org/bot"+testToken+"/sendMessage",
		telegramURL(&pb.TelegramChannel{BotToken: testToken}))
}

// Errors are stored on alerts everyone can see, so they never carry a webhook's URL or a bot's token.
func TestErrorsDontShowSecrets(t *testing.T) {
	s := newSender()
	ctx := context.Background()

	srv, _ := channelServer(t, http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`)
	tg := &pb.AlertChannel{Config: &pb.AlertChannel_Telegram{Telegram: &pb.TelegramChannel{
		BotToken: testToken, ChatId: "42", ApiUrl: srv.URL}}}
	err := s.send(ctx, tg, diskMessage())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "answered 400 Bad Request: Bad Request: chat not found")
	assert.NotContains(t, err.Error(), testToken)

	// Nothing listens: the transport's error would name the URL.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	l.Close()
	for _, ch := range []*pb.AlertChannel{
		{Config: &pb.AlertChannel_Slack{Slack: &pb.SlackChannel{Url: "http://" + addr + "/services/T0/B0/slack-secret"}}},
		{Config: &pb.AlertChannel_Discord{Discord: &pb.DiscordChannel{Url: "http://" + addr + "/api/webhooks/1/discord-secret"}}},
		{Config: &pb.AlertChannel_Teams{Teams: &pb.TeamsChannel{Url: "http://" + addr + "/invoke?sig=teams-secret"}}},
		{Config: &pb.AlertChannel_Telegram{Telegram: &pb.TelegramChannel{BotToken: testToken, ChatId: "1",
			ApiUrl: "http://" + addr}}},
	} {
		err := s.send(ctx, ch, diskMessage())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sending to "+addr)
		for _, secret := range []string{"secret", testToken} {
			assert.NotContains(t, err.Error(), secret)
		}
	}
}

func TestNewChannelValidation(t *testing.T) {
	ok := []*pb.AlertChannel{
		{Name: "d", Config: &pb.AlertChannel_Discord{Discord: &pb.DiscordChannel{Url: "https://discord.com/api/webhooks/1/x"}}},
		{Name: "t", Config: &pb.AlertChannel_Teams{Teams: &pb.TeamsChannel{Url: "https://example.logic.azure.com/x"}}},
		{Name: "g", Config: &pb.AlertChannel_Telegram{Telegram: &pb.TelegramChannel{BotToken: testToken, ChatId: "-1001234567890"}}},
		{Name: "h", Config: &pb.AlertChannel_Telegram{Telegram: &pb.TelegramChannel{BotToken: testToken, ChatId: "@ops_alerts",
			ApiUrl: "http://10.0.0.5:8081"}}},
	}
	for _, c := range ok {
		assert.NoError(t, validateChannel(c), c.Name)
	}
	for name, c := range map[string]*pb.AlertChannel{
		"discord URL": {Name: "x", Config: &pb.AlertChannel_Discord{Discord: &pb.DiscordChannel{Url: "discord.com/x"}}},
		"teams URL":   {Name: "x", Config: &pb.AlertChannel_Teams{Teams: &pb.TeamsChannel{}}},
		"token":       {Name: "x", Config: &pb.AlertChannel_Telegram{Telegram: &pb.TelegramChannel{BotToken: "nope", ChatId: "1"}}},
		"chat":        {Name: "x", Config: &pb.AlertChannel_Telegram{Telegram: &pb.TelegramChannel{BotToken: testToken, ChatId: "ops"}}},
		"api URL": {Name: "x", Config: &pb.AlertChannel_Telegram{Telegram: &pb.TelegramChannel{BotToken: testToken, ChatId: "1",
			ApiUrl: "api.telegram.org"}}},
	} {
		assert.Error(t, validateChannel(c), name)
	}
}
