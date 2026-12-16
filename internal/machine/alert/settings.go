// Package alert watches the cluster and sends notifications when something goes wrong. Each machine checks the rules
// about itself; the up machine with the lowest ID checks the cluster-wide ones. Rules, overrides, channels and alerts
// live in the cluster store, so every machine sees them and alerts keep coming with no client connected.
package alert

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Namespace is where alert settings and alerts live in the cluster store.
const Namespace = "alerts"

const (
	settingsKey            = "settings"
	machineOverridePrefix  = "override/machine/"
	serviceOverridePrefix  = "override/service/"
	channelPrefix          = ChannelPrefix
	alertPrefix            = "alert/"
	maxRuleDuration        = 24 * time.Hour
	minRestartWindow       = time.Minute
	defaultAlertListLength = 200
)

// Rule names, as in an alert's rule and the settings' fields.
const (
	RuleMachineDown     = "machine_down"
	RuleCPU             = "cpu"
	RuleMemory          = "memory"
	RuleDisk            = "disk"
	RuleRestartLoop     = "restart_loop"
	RuleContainerDown   = "container_down"
	RuleServiceDegraded = "service_degraded"
	RuleSnapshotFailed  = "snapshot_failed"
	RuleDeployFailed    = "deploy_failed"
	RuleBuildFailed     = "build_failed"
	RuleCertExpiry      = "certificate_expiry"
	RuleJobFailed       = "job_failed"
)

// Store is the cluster store's keyspace for alerts.
type Store interface {
	Get(ctx context.Context, key string) (store.Record, error)
	Put(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string, opts store.KeyspaceDeleteOptions) error
	List(ctx context.Context, prefix string, opts store.KeyspaceListOptions) ([]store.Record, error)
}

// DefaultSettings are the rules of a cluster that hasn't changed them: every rule on.
func DefaultSettings() *pb.AlertSettings {
	return &pb.AlertSettings{
		MachineDown:       &pb.AlertRule{Enabled: true, ForSeconds: 120},
		Cpu:               &pb.AlertThreshold{Enabled: true, Percent: 90, ForSeconds: 600},
		Memory:            &pb.AlertThreshold{Enabled: true, Percent: 90, ForSeconds: 300},
		Disk:              &pb.DiskAlertRule{Enabled: true, WarningPercent: 85, CriticalPercent: 95},
		RestartLoop:       &pb.RestartLoopRule{Enabled: true, Restarts: 3, WindowSeconds: 600},
		ContainerDown:     &pb.AlertRule{Enabled: true, ForSeconds: 300},
		ServiceDegraded:   &pb.AlertRule{Enabled: true, ForSeconds: 300},
		SnapshotFailed:    &pb.AlertRule{Enabled: true},
		DeployFailed:      &pb.AlertRule{Enabled: true},
		BuildFailed:       &pb.AlertRule{Enabled: true},
		CertificateExpiry: &pb.CertificateExpiryRule{Enabled: true, WarningDays: 14, CriticalDays: 3},
		JobFailed:         &pb.AlertRule{Enabled: true},
	}
}

// fillDefaults sets every rule that s doesn't have to its default, so a rule added in a later version starts on.
func fillDefaults(s *pb.AlertSettings) *pb.AlertSettings {
	d := DefaultSettings()
	if s.MachineDown == nil {
		s.MachineDown = d.MachineDown
	}
	if s.Cpu == nil {
		s.Cpu = d.Cpu
	}
	if s.Memory == nil {
		s.Memory = d.Memory
	}
	if s.Disk == nil {
		s.Disk = d.Disk
	}
	if s.RestartLoop == nil {
		s.RestartLoop = d.RestartLoop
	}
	if s.ContainerDown == nil {
		s.ContainerDown = d.ContainerDown
	}
	if s.ServiceDegraded == nil {
		s.ServiceDegraded = d.ServiceDegraded
	}
	if s.SnapshotFailed == nil {
		s.SnapshotFailed = d.SnapshotFailed
	}
	if s.DeployFailed == nil {
		s.DeployFailed = d.DeployFailed
	}
	if s.BuildFailed == nil {
		s.BuildFailed = d.BuildFailed
	}
	if s.CertificateExpiry == nil {
		s.CertificateExpiry = d.CertificateExpiry
	}
	if s.JobFailed == nil {
		s.JobFailed = d.JobFailed
	}
	return s
}

func validateSettings(s *pb.AlertSettings) error {
	if len(s.ClusterName) > 100 {
		return errors.New("cluster name: at most 100 characters")
	}
	for name, r := range map[string]*pb.AlertRule{
		RuleMachineDown: s.MachineDown, RuleContainerDown: s.ContainerDown, RuleServiceDegraded: s.ServiceDegraded,
	} {
		if err := validateRule(name, r); err != nil {
			return err
		}
	}
	if err := validateThreshold(RuleCPU, s.Cpu); err != nil {
		return err
	}
	if err := validateThreshold(RuleMemory, s.Memory); err != nil {
		return err
	}
	if err := validateDisk(s.Disk); err != nil {
		return err
	}
	if err := validateCertExpiry(s.CertificateExpiry); err != nil {
		return err
	}
	return validateRestartLoop(s.RestartLoop)
}

func validateRule(name string, r *pb.AlertRule) error {
	if r == nil {
		return nil
	}
	if r.ForSeconds < 0 || time.Duration(r.ForSeconds)*time.Second > maxRuleDuration {
		return fmt.Errorf("%s: the duration must be between 0 and 24 hours", name)
	}
	return nil
}

func validateThreshold(name string, t *pb.AlertThreshold) error {
	if t == nil {
		return nil
	}
	if t.Percent < 1 || t.Percent > 100 {
		return fmt.Errorf("%s: the limit must be between 1%% and 100%%", name)
	}
	if t.ForSeconds < 0 || time.Duration(t.ForSeconds)*time.Second > maxRuleDuration {
		return fmt.Errorf("%s: the duration must be between 0 and 24 hours", name)
	}
	return nil
}

func validateCertExpiry(r *pb.CertificateExpiryRule) error {
	if r == nil {
		return nil
	}
	if r.WarningDays < 1 || r.WarningDays > 90 || r.CriticalDays < 1 || r.CriticalDays > 90 {
		return fmt.Errorf("%s: days must be between 1 and 90", RuleCertExpiry)
	}
	if r.CriticalDays > r.WarningDays {
		return fmt.Errorf("%s: the critical days must be at most the warning days", RuleCertExpiry)
	}
	return nil
}

func validateDisk(d *pb.DiskAlertRule) error {
	if d == nil {
		return nil
	}
	if d.WarningPercent < 1 || d.WarningPercent > 100 || d.CriticalPercent < 1 || d.CriticalPercent > 100 {
		return errors.New("disk: the limits must be between 1% and 100%")
	}
	if d.CriticalPercent < d.WarningPercent {
		return errors.New("disk: the critical limit can't be below the warning limit")
	}
	return nil
}

func validateRestartLoop(r *pb.RestartLoopRule) error {
	if r == nil {
		return nil
	}
	if r.Restarts < 1 || r.Restarts > 100 {
		return errors.New("restart_loop: the number of restarts must be between 1 and 100")
	}
	w := time.Duration(r.WindowSeconds) * time.Second
	if w < minRestartWindow || w > maxRuleDuration {
		return errors.New("restart_loop: the window must be between a minute and 24 hours")
	}
	return nil
}

var (
	channelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)
	botToken    = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)
	chatID      = regexp.MustCompile(`^(-?[0-9]+|@[A-Za-z][A-Za-z0-9_]{3,})$`)
)

func validateChannel(c *pb.AlertChannel) error {
	if !channelName.MatchString(c.Name) {
		return fmt.Errorf("channel name %q: use letters, digits, '-' and '_', at most 63", c.Name)
	}
	switch cfg := c.Config.(type) {
	case *pb.AlertChannel_Webhook:
		return validateURL("webhook URL", cfg.Webhook.GetUrl())
	case *pb.AlertChannel_Slack:
		return validateURL("Slack webhook URL", cfg.Slack.GetUrl())
	case *pb.AlertChannel_Discord:
		return validateURL("Discord webhook URL", cfg.Discord.GetUrl())
	case *pb.AlertChannel_Teams:
		return validateURL("Teams workflow URL", cfg.Teams.GetUrl())
	case *pb.AlertChannel_Telegram:
		t := cfg.Telegram
		switch {
		case !botToken.MatchString(t.BotToken):
			return errors.New("the Telegram bot token is the one @BotFather gave, like 123456:ABC-DEF")
		case !chatID.MatchString(t.ChatId):
			return errors.New("the Telegram chat is a numeric ID, such as -1001234567890, or @channelname")
		case t.ApiUrl != "":
			return validateURL("Telegram Bot API URL", t.ApiUrl)
		}
		return nil
	case *pb.AlertChannel_Email:
		e := cfg.Email
		switch {
		case e.Host == "" || strings.ContainsAny(e.Host, "/@ "):
			return errors.New("SMTP host is a name or address, without a scheme or path")
		case e.Port < 0 || e.Port > 65535:
			return errors.New("SMTP port must be between 1 and 65535")
		case e.Password != "" && e.Username == "":
			return errors.New("an SMTP password needs a username")
		case len(e.To) == 0:
			return errors.New("email needs at least one recipient")
		}
		if _, err := mail.ParseAddress(e.From); err != nil {
			return fmt.Errorf("from address %q: %w", e.From, err)
		}
		for _, to := range e.To {
			if _, err := mail.ParseAddress(to); err != nil {
				return fmt.Errorf("recipient %q: %w", to, err)
			}
		}
		return nil
	default:
		return errors.New("a channel needs webhook, Slack, email, Discord, Teams or Telegram settings")
	}
}

func validateURL(what, s string) error {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("%s must be an http or https URL", what)
	}
	return nil
}

// settings reads and writes alert settings in the cluster store.
type settings struct {
	s Store
}

func (s settings) get(ctx context.Context) (*pb.AlertSettings, error) {
	out := &pb.AlertSettings{}
	if err := s.load(ctx, settingsKey, out); err != nil {
		if errors.Is(err, store.ErrKeyNotFound) {
			return DefaultSettings(), nil
		}
		return nil, err
	}
	return fillDefaults(out), nil
}

func (s settings) put(ctx context.Context, v *pb.AlertSettings) error {
	return s.save(ctx, settingsKey, v)
}

func (s settings) machineOverrides(ctx context.Context) (map[string]*pb.MachineAlertOverride, error) {
	out := map[string]*pb.MachineAlertOverride{}
	err := s.list(ctx, machineOverridePrefix, func() proto.Message { return &pb.MachineAlertOverride{} },
		func(m proto.Message) {
			o := m.(*pb.MachineAlertOverride)
			out[o.MachineId] = o
		})
	return out, err
}

func (s settings) serviceOverrides(ctx context.Context) (map[string]*pb.ServiceAlertOverride, error) {
	out := map[string]*pb.ServiceAlertOverride{}
	err := s.list(ctx, serviceOverridePrefix, func() proto.Message { return &pb.ServiceAlertOverride{} },
		func(m proto.Message) {
			o := m.(*pb.ServiceAlertOverride)
			out[o.Service] = o
		})
	return out, err
}

func (s settings) channels(ctx context.Context) (map[string]*pb.AlertChannel, error) {
	out := map[string]*pb.AlertChannel{}
	err := s.list(ctx, channelPrefix, func() proto.Message { return &pb.AlertChannel{} }, func(m proto.Message) {
		c := m.(*pb.AlertChannel)
		out[c.Name] = c
	})
	return out, err
}

func (s settings) load(ctx context.Context, key string, m proto.Message) error {
	rec, err := s.s.Get(ctx, key)
	if err != nil {
		return err
	}
	return protojson.Unmarshal(rec.Value, m)
}

func (s settings) save(ctx context.Context, key string, m proto.Message) error {
	b, err := protojson.Marshal(m)
	if err != nil {
		return err
	}
	return s.s.Put(ctx, key, b)
}

// list decodes every record under prefix. A record that doesn't decode is skipped, so one bad record doesn't stop
// the others.
func (s settings) list(ctx context.Context, prefix string, newMsg func() proto.Message, add func(proto.Message)) error {
	recs, err := s.s.List(ctx, prefix, store.KeyspaceListOptions{})
	if err != nil {
		return err
	}
	for _, r := range recs {
		m := newMsg()
		if protojson.Unmarshal(r.Value, m) == nil {
			add(m)
		}
	}
	return nil
}

func emptyMachineOverride(o *pb.MachineAlertOverride) bool {
	return o.Cpu == nil && o.Memory == nil && o.Disk == nil
}

func emptyServiceOverride(o *pb.ServiceAlertOverride) bool {
	return o.RestartLoop == nil && o.ContainerDown == nil && o.ServiceDegraded == nil && o.JobFailed == nil
}

// forDuration is a rule's duration.
func forDuration(seconds int64) time.Duration { return time.Duration(seconds) * time.Second }

// ChannelPrefix starts the keys of the channels, which hold secrets.
const ChannelPrefix = "channel/"
