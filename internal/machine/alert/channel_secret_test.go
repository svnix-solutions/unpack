package alert

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestListChannelsLeavesSecretsOut(t *testing.T) {
	e := newEnv(t)
	s := e.server("m1")
	ctx := context.Background()
	e.addWebhook(t, s)
	for _, c := range []*pb.AlertChannel{
		{Name: "slack", Config: &pb.AlertChannel_Slack{Slack: &pb.SlackChannel{
			Url: "https://hooks.slack.com/services/T000/B000/XXXXXXXX"}}},
		{Name: "tg", Config: &pb.AlertChannel_Telegram{Telegram: &pb.TelegramChannel{
			BotToken: "123456:ABC-secret", ChatId: "-100"}}},
		{Name: "mail", Config: &pb.AlertChannel_Email{Email: &pb.EmailChannel{
			Host: "smtp", Username: "u", Password: "pw", From: "a@b.c", To: []string{"d@e.f"}}}},
	} {
		out, err := s.PutChannel(ctx, c)
		require.NoError(t, err)
		assert.True(t, out.Secret.GetSet(), c.Name)
	}

	resp, err := s.ListChannels(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	byName := map[string]*pb.AlertChannel{}
	for _, c := range resp.Channels {
		byName[c.Name] = c
		assert.True(t, c.Secret.GetSet(), c.Name)
	}
	assert.Empty(t, byName["hook"].GetWebhook().Secret)
	assert.Equal(t, e.url, byName["hook"].GetWebhook().Url)
	assert.Empty(t, byName["slack"].GetSlack().Url)
	assert.Equal(t, "hooks.slack.com/services/T0…", byName["slack"].Secret.Hint)
	assert.Empty(t, byName["tg"].GetTelegram().BotToken)
	assert.Equal(t, "123456", byName["tg"].Secret.Hint)
	assert.Equal(t, "-100", byName["tg"].GetTelegram().ChatId)
	assert.Empty(t, byName["mail"].GetEmail().Password)

	// The redacted channels are what a client sends back: the stored secrets are kept.
	for _, c := range resp.Channels {
		_, err = s.PutChannel(ctx, c)
		require.NoError(t, err, c.Name)
	}
	stored, err := s.settings.channels(ctx)
	require.NoError(t, err)
	assert.Equal(t, "s3cret", stored["hook"].GetWebhook().Secret)
	assert.Equal(t, "https://hooks.slack.com/services/T000/B000/XXXXXXXX", stored["slack"].GetSlack().Url)
	assert.Equal(t, "123456:ABC-secret", stored["tg"].GetTelegram().BotToken)
	assert.Equal(t, "pw", stored["mail"].GetEmail().Password)

	// A new username drops the old password; a new type doesn't inherit the old secret.
	resp, err = s.ListChannels(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	for _, c := range resp.Channels {
		byName[c.Name] = c
	}
	mail := byName["mail"]
	mail.GetEmail().Username = "other"
	_, err = s.PutChannel(ctx, mail)
	require.NoError(t, err)
	stored, _ = s.settings.channels(ctx)
	assert.Empty(t, stored["mail"].GetEmail().Password)

	_, err = s.PutChannel(ctx, &pb.AlertChannel{Name: "slack",
		Config: &pb.AlertChannel_Discord{Discord: &pb.DiscordChannel{}}})
	assert.Error(t, err)

	// A test of a stored channel uses its stored secret.
	_, err = s.TestChannel(ctx, byName["hook"])
	require.NoError(t, err)
	sigs := e.recv.sigs
	require.NotEmpty(t, sigs)
	assert.NotEqual(t, "BAD", sigs[len(sigs)-1])
}
