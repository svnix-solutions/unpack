package alert

import (
	"net/url"
	"strings"

	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/protobuf/proto"
)

// redactChannel returns a copy of c without its secret, and with a description of it instead.
func redactChannel(c *pb.AlertChannel) *pb.AlertChannel {
	out := proto.Clone(c).(*pb.AlertChannel)
	sec := &pb.ChannelSecret{}
	switch cfg := out.Config.(type) {
	case *pb.AlertChannel_Webhook:
		sec.Set = cfg.Webhook.Secret != ""
		cfg.Webhook.Secret = ""
	case *pb.AlertChannel_Slack:
		sec.Set, sec.Hint = cfg.Slack.Url != "", urlHint(cfg.Slack.Url)
		cfg.Slack.Url = ""
	case *pb.AlertChannel_Discord:
		sec.Set, sec.Hint = cfg.Discord.Url != "", urlHint(cfg.Discord.Url)
		cfg.Discord.Url = ""
	case *pb.AlertChannel_Teams:
		sec.Set, sec.Hint = cfg.Teams.Url != "", urlHint(cfg.Teams.Url)
		cfg.Teams.Url = ""
	case *pb.AlertChannel_Telegram:
		sec.Set = cfg.Telegram.BotToken != ""
		if id, _, ok := strings.Cut(cfg.Telegram.BotToken, ":"); ok {
			sec.Hint = id
		}
		cfg.Telegram.BotToken = ""
	case *pb.AlertChannel_Email:
		sec.Set = cfg.Email.Password != ""
		cfg.Email.Password = ""
	}
	out.Secret = sec
	return out
}

// urlHint is the host and the start of the path of a webhook URL, whose full path is the secret.
func urlHint(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return ""
	}
	path := u.Path
	if r := []rune(path); len(r) > 12 {
		path = string(r[:12]) + "…"
	}
	return u.Host + path
}

// keepSecret fills in the secret a request for channel c leaves empty from old, the stored channel of the same name,
// when both are of the same type. An email password is only kept for the same username.
func keepSecret(c, old *pb.AlertChannel) {
	c.Secret = nil
	if old == nil {
		return
	}
	switch cfg := c.Config.(type) {
	case *pb.AlertChannel_Webhook:
		if o := old.GetWebhook(); o != nil && cfg.Webhook.Secret == "" {
			cfg.Webhook.Secret = o.Secret
		}
	case *pb.AlertChannel_Slack:
		if o := old.GetSlack(); o != nil && cfg.Slack.Url == "" {
			cfg.Slack.Url = o.Url
		}
	case *pb.AlertChannel_Discord:
		if o := old.GetDiscord(); o != nil && cfg.Discord.Url == "" {
			cfg.Discord.Url = o.Url
		}
	case *pb.AlertChannel_Teams:
		if o := old.GetTeams(); o != nil && cfg.Teams.Url == "" {
			cfg.Teams.Url = o.Url
		}
	case *pb.AlertChannel_Telegram:
		if o := old.GetTelegram(); o != nil && cfg.Telegram.BotToken == "" {
			cfg.Telegram.BotToken = o.BotToken
		}
	case *pb.AlertChannel_Email:
		if o := old.GetEmail(); o != nil && cfg.Email.Password == "" && o.Username == cfg.Email.Username {
			cfg.Email.Password = o.Password
		}
	}
}
