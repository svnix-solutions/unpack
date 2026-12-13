package alert

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/stats"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

type memStore struct {
	mu sync.Mutex
	m  map[string][]byte
}

func newMemStore() *memStore { return &memStore{m: map[string][]byte{}} }

func (k *memStore) Get(_ context.Context, key string) (store.Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.m[key]
	if !ok {
		return store.Record{}, store.ErrKeyNotFound
	}
	return store.Record{Key: key, Value: v}, nil
}

func (k *memStore) Put(_ context.Context, key string, value []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[key] = slices.Clone(value)
	return nil
}

func (k *memStore) Delete(_ context.Context, key string, _ store.KeyspaceDeleteOptions) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.m, key)
	return nil
}

func (k *memStore) List(_ context.Context, prefix string, _ store.KeyspaceListOptions) ([]store.Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []store.Record
	for key, v := range k.m {
		if strings.HasPrefix(key, prefix) {
			out = append(out, store.Record{Key: key, Value: v})
		}
	}
	slices.SortFunc(out, func(a, b store.Record) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

type fakeCluster struct {
	mu         sync.Mutex
	members    []Member
	containers []Container
}

func (f *fakeCluster) Members(context.Context) ([]Member, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.members), nil
}

func (f *fakeCluster) Containers(_ context.Context, machineIDs ...string) ([]Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Container
	for _, c := range f.containers {
		if len(machineIDs) == 0 || slices.Contains(machineIDs, c.MachineID) {
			out = append(out, c)
		}
	}
	return out, nil
}

// receiver records the webhook bodies it gets, and fails while fail is set.
type receiver struct {
	mu     sync.Mutex
	bodies []WebhookPayload
	sigs   []string
	fail   bool
}

func (r *receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		http.Error(w, "down for maintenance", http.StatusServiceUnavailable)
		return
	}
	b, _ := io.ReadAll(req.Body)
	var p WebhookPayload
	_ = json.Unmarshal(b, &p)
	r.bodies = append(r.bodies, p)
	r.sigs = append(r.sigs, req.Header.Get("X-Unpack-Signature"))
	if Sign("s3cret", b) != req.Header.Get("X-Unpack-Signature") {
		r.sigs[len(r.sigs)-1] = "BAD"
	}
}

func (r *receiver) events() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, b := range r.bodies {
		out = append(out, b.Event+" "+b.Alert.Rule)
	}
	return out
}

type env struct {
	store   *memStore
	cluster *fakeCluster
	recv    *receiver
	url     string
	clock   time.Time
	metrics stats.Snapshot
}

func newEnv(t *testing.T) *env {
	e := &env{store: newMemStore(), recv: &receiver{}, clock: t0,
		cluster: &fakeCluster{members: []Member{{ID: "m1", Name: "node-1", Up: true}, {ID: "m2", Name: "node-2", Up: true}}}}
	srv := httptest.NewServer(e.recv)
	t.Cleanup(srv.Close)
	e.url = srv.URL
	e.metrics = stats.Snapshot{Time: t0, Samples: []stats.EntitySample{machineSample(0.2, 2, 1000, 800), fsSample("/", 10, 90)}}
	return e
}

func (e *env) server(id string) *Server {
	s := NewServer(e.store, e.cluster, func() (stats.Snapshot, bool) {
		m := e.metrics
		m.Time = e.clock
		return m, true
	}, func() string { return id })
	s.now = func() time.Time { return e.clock }
	return s
}

func (e *env) addWebhook(t *testing.T, s *Server) {
	_, err := s.PutChannel(context.Background(), &pb.AlertChannel{Name: "hook",
		Config: &pb.AlertChannel_Webhook{Webhook: &pb.WebhookChannel{Url: e.url, Secret: "s3cret"}}})
	require.NoError(t, err)
}

func (e *env) tick(servers ...*Server) {
	for _, s := range servers {
		s.check(context.Background())
		s.deliver(context.Background())
	}
}

func TestDiskAlertFiresOnceAndResolvesOnce(t *testing.T) {
	e := newEnv(t)
	s1 := e.server("m1")
	e.addWebhook(t, s1)

	e.metrics.Samples[1] = fsSample("/", 90, 10)
	e.tick(s1)
	e.clock = e.clock.Add(15 * time.Second)
	e.tick(s1)
	assert.Equal(t, []string{"firing disk"}, e.recv.events())
	assert.Equal(t, []string{"BAD"}[:0], slices.DeleteFunc(slices.Clone(e.recv.sigs), func(s string) bool { return s != "BAD" }),
		"every body is signed with the secret")
	assert.Equal(t, "Warning: Disk / on node-1 is 90% full (limit 85%)", e.recv.bodies[0].Text)

	e.metrics.Samples[1] = fsSample("/", 10, 90)
	e.clock = e.clock.Add(15 * time.Second)
	e.tick(s1)
	e.clock = e.clock.Add(15 * time.Second)
	e.tick(s1)
	assert.Equal(t, []string{"firing disk", "resolved disk"}, e.recv.events())

	list, err := s1.ListAlerts(context.Background(), &pb.ListAlertsRequest{})
	require.NoError(t, err)
	require.Len(t, list.Alerts, 1)
	a := list.Alerts[0]
	assert.Equal(t, pb.Alert_ALERT_RESOLVED, a.State)
	require.Len(t, a.Notifications, 2)
	for _, n := range a.Notifications {
		assert.Equal(t, pb.AlertNotification_DELIVERY_SENT, n.Status)
	}
}

func TestMachineDownIsSentByTheLeaderOnly(t *testing.T) {
	e := newEnv(t)
	s1, s2 := e.server("m1"), e.server("m2")
	e.addWebhook(t, s1)
	e.cluster.members = []Member{{ID: "m1", Name: "node-1", Up: true}, {ID: "m2", Name: "node-2", Up: true},
		{ID: "m3", Name: "node-3", Down: true}}
	for range 10 {
		e.tick(s1, s2)
		e.clock = e.clock.Add(15 * time.Second)
	}
	assert.Equal(t, []string{"firing machine_down"}, e.recv.events())

	// m1 goes down too: m2 takes over the cluster-wide rules, and resolves node-3 once it's back, without sending
	// the alert again.
	e.cluster.members = []Member{{ID: "m1", Name: "node-1", Down: true}, {ID: "m2", Name: "node-2", Up: true},
		{ID: "m3", Name: "node-3", Up: true}}
	e.tick(s2)
	events := e.recv.events()
	assert.Equal(t, "firing machine_down", events[0])
	assert.Contains(t, events, "resolved machine_down")
	assert.NotContains(t, events[1:], "firing machine_down")
}

func TestFailedNotificationsAreRetriedThenGivenUp(t *testing.T) {
	e := newEnv(t)
	s1 := e.server("m1")
	e.addWebhook(t, s1)
	e.recv.fail = true

	_, err := s1.RaiseAlert(context.Background(), &pb.RaiseAlertRequest{Rule: RuleDeployFailed,
		Summary: "Deploy of web failed: image not found", Service: "web"})
	require.NoError(t, err)
	s1.deliver(context.Background())
	alerts, _ := s1.ListAlerts(context.Background(), &pb.ListAlertsRequest{})
	n := alerts.Alerts[0].Notifications[0]
	assert.Equal(t, pb.AlertNotification_DELIVERY_PENDING, n.Status)
	assert.Equal(t, int32(1), n.Attempts)
	assert.Contains(t, n.Error, "503")

	// It works on a later attempt.
	e.recv.fail = false
	e.clock = e.clock.Add(retryAfter(1))
	s1.deliver(context.Background())
	assert.Equal(t, []string{"firing deploy_failed"}, e.recv.events())

	// A notification that keeps failing is given up after an hour.
	e.recv.fail = true
	_, err = s1.RaiseAlert(context.Background(), &pb.RaiseAlertRequest{Rule: RuleBuildFailed, Summary: "Build failed"})
	require.NoError(t, err)
	for e.clock.Sub(t0) < 3*time.Hour {
		s1.deliver(context.Background())
		e.clock = e.clock.Add(maxRetry)
	}
	alerts, _ = s1.ListAlerts(context.Background(), &pb.ListAlertsRequest{})
	for _, a := range alerts.Alerts {
		if a.Rule == RuleBuildFailed {
			assert.Equal(t, pb.AlertNotification_DELIVERY_FAILED, a.Notifications[0].Status)
		}
	}
}

func TestEventRuleOffRecordsNothing(t *testing.T) {
	e := newEnv(t)
	s1 := e.server("m1")
	st := DefaultSettings()
	st.DeployFailed.Enabled = false
	_, err := s1.SetSettings(context.Background(), st)
	require.NoError(t, err)
	_, err = s1.RaiseAlert(context.Background(), &pb.RaiseAlertRequest{Rule: RuleDeployFailed, Summary: "x"})
	require.NoError(t, err)
	alerts, _ := s1.ListAlerts(context.Background(), &pb.ListAlertsRequest{})
	assert.Empty(t, alerts.Alerts)
}

func TestTakeOverPendingNotificationsOfADownMachine(t *testing.T) {
	e := newEnv(t)
	s1, s2 := e.server("m1"), e.server("m2")
	e.addWebhook(t, s1)
	e.recv.fail = true
	_, err := s2.RaiseAlert(context.Background(), &pb.RaiseAlertRequest{Rule: RuleDeployFailed, Summary: "x"})
	require.NoError(t, err)
	s2.deliver(context.Background())
	e.recv.fail = false

	// m2 goes down before it sends it: the leader, m1, takes it over.
	e.cluster.members = []Member{{ID: "m1", Name: "node-1", Up: true}, {ID: "m2", Name: "node-2", Down: true}}
	e.clock = e.clock.Add(time.Minute)
	e.tick(s1)
	assert.Equal(t, []string{"firing deploy_failed"}, e.recv.events())
}

func TestSettingsValidationAndOverrides(t *testing.T) {
	e := newEnv(t)
	s := e.server("m1")
	ctx := context.Background()

	got, err := s.GetSettings(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.True(t, got.Cpu.Enabled)

	bad := DefaultSettings()
	bad.Disk.CriticalPercent = 50
	_, err = s.SetSettings(ctx, bad)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	// A rule left out gets its default.
	st, err := s.SetSettings(ctx, &pb.AlertSettings{ClusterName: "prod", Cpu: &pb.AlertThreshold{Percent: 80, ForSeconds: 60}})
	require.NoError(t, err)
	assert.False(t, st.Cpu.Enabled)
	assert.True(t, st.Memory.Enabled)
	assert.Equal(t, "prod", st.ClusterName)

	o, err := s.SetMachineOverride(ctx, &pb.MachineAlertOverride{Machine: "node-2",
		Disk: &pb.DiskAlertRule{Enabled: true, WarningPercent: 90, CriticalPercent: 97}})
	require.NoError(t, err)
	assert.Equal(t, "m2", o.MachineId)
	_, err = s.SetMachineOverride(ctx, &pb.MachineAlertOverride{Machine: "nope", Cpu: &pb.AlertThreshold{}})
	assert.Equal(t, codes.NotFound, status.Code(err))
	_, err = s.SetServiceOverride(ctx, &pb.ServiceAlertOverride{Service: "batch", ContainerDown: &pb.AlertRule{}})
	require.NoError(t, err)

	all, err := s.ListOverrides(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	require.Len(t, all.Machines, 1)
	assert.Equal(t, "node-2", all.Machines[0].MachineName)
	require.Len(t, all.Services, 1)

	// An override with no rules removes it.
	_, err = s.SetServiceOverride(ctx, &pb.ServiceAlertOverride{Service: "batch"})
	require.NoError(t, err)
	all, _ = s.ListOverrides(ctx, &emptypb.Empty{})
	assert.Empty(t, all.Services)
}

func TestChannelValidation(t *testing.T) {
	for name, c := range map[string]*pb.AlertChannel{
		"no config":   {Name: "x"},
		"bad name":    {Name: "a b", Config: &pb.AlertChannel_Slack{Slack: &pb.SlackChannel{Url: "https://x"}}},
		"bad URL":     {Name: "x", Config: &pb.AlertChannel_Webhook{Webhook: &pb.WebhookChannel{Url: "ftp://x"}}},
		"no to":       {Name: "x", Config: &pb.AlertChannel_Email{Email: &pb.EmailChannel{Host: "smtp", From: "a@b.c"}}},
		"bad address": {Name: "x", Config: &pb.AlertChannel_Email{Email: &pb.EmailChannel{Host: "smtp", From: "a@b.c", To: []string{"nope"}}}},
	} {
		assert.Error(t, validateChannel(c), name)
	}
}

// smtpServer is a minimal SMTP server that keeps the last message.
func smtpServer(t *testing.T) (addr string, last func() string) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	var mu sync.Mutex
	var msg string
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				say := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }
				say("220 test ESMTP")
				var data strings.Builder
				inData := false
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if inData {
						if line == ".\r\n" {
							inData = false
							mu.Lock()
							msg = data.String()
							mu.Unlock()
							say("250 queued")
							continue
						}
						data.WriteString(line)
						continue
					}
					switch cmd := strings.ToUpper(strings.TrimSpace(line)); {
					case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
						say("250 test")
					case cmd == "DATA":
						inData = true
						say("354 go ahead")
					case cmd == "QUIT":
						say("221 bye")
						return
					default:
						say("250 ok")
					}
				}
			}()
		}
	}()
	return l.Addr().String(), func() string {
		mu.Lock()
		defer mu.Unlock()
		return msg
	}
}

func TestEmailAndSlack(t *testing.T) {
	e := newEnv(t)
	s := e.server("m1")
	addr, last := smtpServer(t)
	host, port, _ := net.SplitHostPort(addr)
	var p int32
	for _, c := range port {
		p = p*10 + int32(c-'0')
	}
	email := &pb.AlertChannel{Name: "mail", Config: &pb.AlertChannel_Email{Email: &pb.EmailChannel{
		Host: host, Port: p, Security: pb.EmailChannel_EMAIL_PLAIN, From: "Unpack <unpack@example.com>",
		To: []string{"ops@example.com"}}}}
	_, err := s.TestChannel(context.Background(), email)
	require.NoError(t, err)
	assert.Contains(t, last(), "Subject: Test notification from Unpack, sent by machine node-1")
	assert.Contains(t, last(), "To: <ops@example.com>")

	// STARTTLS is refused by a server that doesn't offer it.
	email.GetEmail().Security = pb.EmailChannel_EMAIL_STARTTLS
	_, err = s.TestChannel(context.Background(), email)
	assert.ErrorContains(t, err, "doesn't offer STARTTLS")

	var got map[string]any
	slack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
	}))
	defer slack.Close()
	m := newMessage("prod", &pb.Alert{Rule: RuleDisk, Severity: pb.AlertSeverity_ALERT_CRITICAL,
		Summary: "Disk / on node-1 is 96% full (limit 95%)", MachineName: "node-1"}, pb.AlertNotification_NOTIFY_FIRING)
	require.NoError(t, s.sender.send(context.Background(),
		&pb.AlertChannel{Config: &pb.AlertChannel_Slack{Slack: &pb.SlackChannel{Url: slack.URL}}}, m))
	assert.Equal(t, "[prod] Critical: Disk / on node-1 is 96% full (limit 95%)", got["text"])
	assert.Len(t, got["blocks"], 2)
}

func TestRetryAfter(t *testing.T) {
	assert.Equal(t, 10*time.Second, retryAfter(1))
	assert.Equal(t, 20*time.Second, retryAfter(2))
	assert.Equal(t, maxRetry, retryAfter(20))
}
