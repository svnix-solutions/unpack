package alert

import (
	"context"
	"fmt"

	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
)

type channelOptions struct {
	criticalOnly bool
	noTest       bool
}

func newChannelCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "channel",
		Short: "Where notifications go: webhooks, Slack, email, Discord, Teams and Telegram.",
		Long: `Where notifications go: webhooks, Slack, email, Discord, Teams and Telegram.

Adding a channel sends a test notification first, from the machine you're connected to; the channel is saved only
if it arrives. Channels are kept in the cluster store with their secrets sealed, so every machine can send.`,
	}

	var opts channelOptions
	var url, secret string
	webhook := &cobra.Command{
		Use:   "add-webhook NAME --url URL",
		Short: "Add a webhook, or replace the channel with that name.",
		Long: `Add a webhook, or replace the channel with that name.

Notifications are posted as JSON. With --secret, the body is signed with HMAC-SHA256 in the X-Unpack-Signature
header, as "sha256=" and the hex digest.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return addChannel(cmd.Context(), cmd, opts, &pb.AlertChannel{Name: args[0],
				Config: &pb.AlertChannel_Webhook{Webhook: &pb.WebhookChannel{Url: url, Secret: secret}}})
		},
	}
	webhook.Flags().StringVar(&url, "url", "", "URL to post notifications to.")
	webhook.Flags().StringVar(&secret, "secret", "", "Secret to sign the bodies with.")

	var slackURL string
	slack := &cobra.Command{
		Use:   "add-slack NAME --url URL",
		Short: "Add a Slack incoming webhook, or replace the channel with that name.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return addChannel(cmd.Context(), cmd, opts, &pb.AlertChannel{Name: args[0],
				Config: &pb.AlertChannel_Slack{Slack: &pb.SlackChannel{Url: slackURL}}})
		},
	}
	slack.Flags().StringVar(&slackURL, "url", "", "The incoming webhook's URL.")

	var e pb.EmailChannel
	var security string
	var port int
	email := &cobra.Command{
		Use:   "add-email NAME --host HOST --from ADDRESS --to ADDRESS",
		Short: "Add email through an SMTP server, or replace the channel with that name.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch security {
			case "starttls":
				e.Security = pb.EmailChannel_EMAIL_STARTTLS
			case "tls":
				e.Security = pb.EmailChannel_EMAIL_TLS
			case "none":
				e.Security = pb.EmailChannel_EMAIL_PLAIN
			default:
				return fmt.Errorf("--security is starttls, tls or none, not %q", security)
			}
			e.Port = int32(port)
			return addChannel(cmd.Context(), cmd, opts, &pb.AlertChannel{Name: args[0],
				Config: &pb.AlertChannel_Email{Email: &e}})
		},
	}
	email.Flags().StringVar(&e.Host, "host", "", "SMTP server.")
	email.Flags().IntVar(&port, "port", 0, "SMTP port: 587 by default, or 465 with --security tls.")
	email.Flags().StringVar(&security, "security", "starttls", "starttls, tls, or none (only on a trusted network).")
	email.Flags().StringVar(&e.Username, "user", "", "SMTP login.")
	email.Flags().StringVar(&e.Password, "password", "", "SMTP password.")
	email.Flags().StringVar(&e.From, "from", "", "Sender address.")
	email.Flags().StringArrayVar(&e.To, "to", nil, "Recipient address. Repeat for more.")

	var discordURL string
	discord := &cobra.Command{
		Use:   "add-discord NAME --url URL",
		Short: "Add a Discord channel's webhook, or replace the channel with that name.",
		Long: `Add a Discord channel's webhook, or replace the channel with that name.

Make the webhook in the Discord channel's settings, under Integrations › Webhooks. Notifications are posted as an
embed, coloured by severity, with mentions turned off.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return addChannel(cmd.Context(), cmd, opts, &pb.AlertChannel{Name: args[0],
				Config: &pb.AlertChannel_Discord{Discord: &pb.DiscordChannel{Url: discordURL}}})
		},
	}
	discord.Flags().StringVar(&discordURL, "url", "", "The webhook's URL.")

	var teamsURL string
	teams := &cobra.Command{
		Use:   "add-teams NAME --url URL",
		Short: "Add a Microsoft Teams workflow webhook, or replace the channel with that name.",
		Long: `Add a Microsoft Teams workflow webhook, or replace the channel with that name.

In Teams, add the Workflows template "Post to a channel when a webhook request is received" to the channel, and
give its URL. Notifications are posted as an Adaptive Card.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return addChannel(cmd.Context(), cmd, opts, &pb.AlertChannel{Name: args[0],
				Config: &pb.AlertChannel_Teams{Teams: &pb.TeamsChannel{Url: teamsURL}}})
		},
	}
	teams.Flags().StringVar(&teamsURL, "url", "", "The workflow's URL.")

	var tg pb.TelegramChannel
	telegram := &cobra.Command{
		Use:   "add-telegram NAME --token TOKEN --chat CHAT",
		Short: "Add a Telegram chat, sent to by a bot, or replace the channel with that name.",
		Long: `Add a Telegram chat, sent to by a bot, or replace the channel with that name.

Make a bot with @BotFather and add it to the group or channel. The chat is its numeric ID, such as -1001234567890,
or @channelname for a public channel.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return addChannel(cmd.Context(), cmd, opts, &pb.AlertChannel{Name: args[0],
				Config: &pb.AlertChannel_Telegram{Telegram: &tg}})
		},
	}
	telegram.Flags().StringVar(&tg.BotToken, "token", "", "The bot's token.")
	telegram.Flags().StringVar(&tg.ChatId, "chat", "", "The chat's ID, or @channelname.")
	telegram.Flags().StringVar(&tg.ApiUrl, "api-url", "", "A self-hosted Bot API server, in place of api.telegram.org.")

	for _, c := range []*cobra.Command{webhook, slack, email, discord, teams, telegram} {
		c.Flags().BoolVar(&opts.criticalOnly, "critical-only", false, "Send only critical alerts.")
		c.Flags().BoolVar(&opts.noTest, "no-test", false, "Save without sending a test notification.")
	}

	ls := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List channels.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			channels, err := c.ListAlertChannels(cmd.Context())
			if err != nil {
				return err
			}
			if len(channels) == 0 {
				fmt.Println("No channels: alerts are recorded, but not sent anywhere.")
				return nil
			}
			t := tui.NewTable()
			t.Headers("NAME", "TYPE", "SENDS", "TO")
			for _, ch := range channels {
				typ, to := describeChannel(ch)
				t.Row(ch.Name, typ, severityName(ch.MinSeverity), to)
			}
			lipgloss.Println(t)
			return nil
		},
	}

	test := &cobra.Command{
		Use:   "test NAME",
		Short: "Send a test notification through a channel.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			channels, err := c.ListAlertChannels(cmd.Context())
			if err != nil {
				return err
			}
			for _, ch := range channels {
				if ch.Name == args[0] {
					if err := c.TestAlertChannel(cmd.Context(), ch); err != nil {
						return err
					}
					fmt.Printf("Sent a test notification to %s.\n", ch.Name)
					return nil
				}
			}
			return fmt.Errorf("no channel named %q", args[0])
		},
	}

	rm := &cobra.Command{
		Use:     "rm NAME",
		Aliases: []string{"remove"},
		Short:   "Remove a channel.",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			return c.RemoveAlertChannel(cmd.Context(), args[0])
		},
	}
	cmd.AddCommand(webhook, slack, email, discord, teams, telegram, ls, test, rm)
	return cmd
}

func addChannel(ctx context.Context, cmd *cobra.Command, opts channelOptions, ch *pb.AlertChannel) error {
	if opts.criticalOnly {
		ch.MinSeverity = pb.AlertSeverity_ALERT_CRITICAL
	}
	c, err := connect(ctx, cmd)
	if err != nil {
		return err
	}
	defer c.Close()
	if !opts.noTest {
		if err := c.TestAlertChannel(ctx, ch); err != nil {
			return err
		}
		fmt.Println("Sent a test notification.")
	}
	if _, err := c.PutAlertChannel(ctx, ch); err != nil {
		return err
	}
	fmt.Printf("Channel %s saved.\n", ch.Name)
	return nil
}

func describeChannel(ch *pb.AlertChannel) (string, string) {
	switch cfg := ch.Config.(type) {
	case *pb.AlertChannel_Webhook:
		return "webhook", cfg.Webhook.Url
	case *pb.AlertChannel_Slack:
		return "slack", "incoming webhook"
	case *pb.AlertChannel_Email:
		return "email", fmt.Sprint(cfg.Email.To)
	case *pb.AlertChannel_Discord:
		return "discord", "webhook"
	case *pb.AlertChannel_Teams:
		return "teams", "workflow"
	case *pb.AlertChannel_Telegram:
		return "telegram", "chat " + cfg.Telegram.ChatId
	}
	return "-", "-"
}
