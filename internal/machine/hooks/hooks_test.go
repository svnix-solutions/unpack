package hooks

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/secrets"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"github.com/svnix-solutions/unpack/internal/machine/store/storetest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const body = `{"ref":"refs/heads/main","after":"0123456789abcdef0123456789abcdef01234567"}`

func newServer(t *testing.T) (*Server, *storetest.Keyspace) {
	t.Helper()
	kv := storetest.NewKeyspace()
	s := NewServer(kv, func(_ context.Context, name string) ([]byte, string, error) {
		switch name {
		case "hook/shop":
			return []byte("s3cret"), "1", nil
		case "hook/broken":
			return nil, "", fmt.Errorf("store unavailable")
		}
		return nil, "", fmt.Errorf("%w: %q", secrets.ErrNotFound, name)
	})
	clock := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	return s, kv
}

func sign(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func deliver(s *Server, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestReceiveGitHub(t *testing.T) {
	s, _ := newServer(t)
	w := deliver(s, http.MethodPost, "/shop", body, map[string]string{
		"X-Hub-Signature-256": sign("s3cret", body), "X-GitHub-Event": "push", "X-GitHub-Delivery": "d-1",
	})
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())

	resp, err := s.ListHookDeliveries(context.Background(), &pb.ListHookDeliveriesRequest{Hook: "shop"})
	require.NoError(t, err)
	require.Len(t, resp.Deliveries, 1)
	d := resp.Deliveries[0]
	assert.Equal(t, "shop", d.Hook)
	assert.Equal(t, "github", d.Source)
	assert.Equal(t, "push", d.Event)
	assert.Equal(t, "d-1", d.DeliveryId)
	assert.Equal(t, body, string(d.Body))
	assert.Contains(t, w.Body.String(), d.Id)
}

func TestReceiveGitLab(t *testing.T) {
	s, _ := newServer(t)
	w := deliver(s, http.MethodPost, "/shop", body, map[string]string{
		"X-Gitlab-Token": "s3cret", "X-Gitlab-Event": "Push Hook", "X-Gitlab-Event-UUID": "u-1",
	})
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	resp, err := s.ListHookDeliveries(context.Background(), &pb.ListHookDeliveriesRequest{})
	require.NoError(t, err)
	require.Len(t, resp.Deliveries, 1)
	assert.Equal(t, "gitlab", resp.Deliveries[0].Source)
	assert.Equal(t, "Push Hook", resp.Deliveries[0].Event)
	assert.Equal(t, "u-1", resp.Deliveries[0].DeliveryId)
}

func TestReceiveRefused(t *testing.T) {
	cases := []struct {
		name, method, path, body string
		headers                  map[string]string
		code                     int
		says                     string
	}{
		{"unsigned", "POST", "/shop", body, nil, 401, "isn't signed"},
		{"wrong signature", "POST", "/shop", body, map[string]string{"X-Hub-Signature-256": sign("other", body)},
			401, "doesn't match"},
		{"signature of another body", "POST", "/shop", body + " ",
			map[string]string{"X-Hub-Signature-256": sign("s3cret", body)}, 401, "doesn't match"},
		{"sha1 signature", "POST", "/shop", body, map[string]string{"X-Hub-Signature-256": "sha1=abcd"},
			401, "doesn't match"},
		{"wrong token", "POST", "/shop", body, map[string]string{"X-Gitlab-Token": "s3cre"}, 401, "doesn't match"},
		{"unknown hook", "POST", "/other", body, map[string]string{"X-Gitlab-Token": "s3cret"}, 404, "no such hook"},
		{"bad name", "POST", "/a/b", body, map[string]string{"X-Gitlab-Token": "s3cret"}, 404, "no such hook"},
		{"root", "POST", "/", body, nil, 404, "no such hook"},
		{"GET", "GET", "/shop", "", nil, 405, "POST"},
		{"too large", "POST", "/shop", strings.Repeat("x", MaxBody+1), map[string]string{"X-Gitlab-Token": "s3cret"},
			413, "1 MiB"},
		{"secret unreadable", "POST", "/broken", body, map[string]string{"X-Gitlab-Token": "x"}, 503, "try again"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, kv := newServer(t)
			w := deliver(s, tc.method, tc.path, tc.body, tc.headers)
			assert.Equal(t, tc.code, w.Code)
			assert.Contains(t, w.Body.String(), tc.says)
			recs, err := kv.List(context.Background(), DeliveryPrefix, storeListAll)
			require.NoError(t, err)
			assert.Empty(t, recs, "nothing is kept")
		})
	}
}

func TestReceiveKeepsAtMostMaxWaiting(t *testing.T) {
	s, _ := newServer(t)
	h := map[string]string{"X-Gitlab-Token": "s3cret"}
	for range MaxWaiting {
		require.Equal(t, http.StatusAccepted, deliver(s, "POST", "/shop", body, h).Code)
	}
	w := deliver(s, "POST", "/shop", body, h)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "100 deliveries are waiting")

	resp, err := s.ListHookDeliveries(context.Background(), &pb.ListHookDeliveriesRequest{Hook: "shop"})
	require.NoError(t, err)
	_, err = s.DeleteHookDeliveries(context.Background(), &pb.DeleteHookDeliveriesRequest{
		Ids: []string{resp.Deliveries[0].Id, "unknown"},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusAccepted, deliver(s, "POST", "/shop", body, h).Code, "room for one more")
}

func TestListOrderAndDelete(t *testing.T) {
	s, _ := newServer(t)
	h := map[string]string{"X-Gitlab-Token": "s3cret"}
	for range 3 {
		require.Equal(t, http.StatusAccepted, deliver(s, "POST", "/shop", body, h).Code)
	}
	ctx := context.Background()
	resp, err := s.ListHookDeliveries(ctx, &pb.ListHookDeliveriesRequest{})
	require.NoError(t, err)
	require.Len(t, resp.Deliveries, 3)
	assert.Less(t, resp.Deliveries[0].Id, resp.Deliveries[1].Id)
	assert.Less(t, resp.Deliveries[1].Id, resp.Deliveries[2].Id)

	_, err = s.DeleteHookDeliveries(ctx, &pb.DeleteHookDeliveriesRequest{Ids: []string{resp.Deliveries[1].Id}})
	require.NoError(t, err)
	left, err := s.ListHookDeliveries(ctx, &pb.ListHookDeliveriesRequest{Hook: "shop"})
	require.NoError(t, err)
	require.Len(t, left.Deliveries, 2)
	assert.Equal(t, resp.Deliveries[0].Id, left.Deliveries[0].Id)
	assert.Equal(t, resp.Deliveries[2].Id, left.Deliveries[1].Id)

	_, err = s.ListHookDeliveries(ctx, &pb.ListHookDeliveriesRequest{Hook: "a/b"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestSettings(t *testing.T) {
	s, _ := newServer(t)
	ctx := context.Background()
	got, err := s.GetHookSettings(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Empty(t, got.Hostname)

	got, err = s.SetHookSettings(ctx, &pb.HookSettings{Hostname: " Hooks.Example.COM. "})
	require.NoError(t, err)
	assert.Equal(t, "hooks.example.com", got.Hostname)
	got, err = s.GetHookSettings(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Equal(t, "hooks.example.com", got.Hostname)

	for _, bad := range []string{"localhost", "10.0.0.1", "*.example.com", "hooks.example.com:443",
		"https://hooks.example.com", "-a.example.com", "a_b.example.com"} {
		_, err = s.SetHookSettings(ctx, &pb.HookSettings{Hostname: bad})
		assert.Equal(t, codes.InvalidArgument, status.Code(err), bad)
	}

	got, err = s.SetHookSettings(ctx, &pb.HookSettings{})
	require.NoError(t, err)
	assert.Empty(t, got.Hostname)
}

var storeListAll = store.KeyspaceListOptions{}

func TestReservedAndBootRoute(t *testing.T) {
	assert.False(t, ValidName("boot"), "boot serves Flatcar installs")
	assert.True(t, ValidName("boot2"))

	s, _ := newServer(t)
	other := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	recv := NewReceiver(s, netip.MustParseAddr("127.0.0.1"), "/boot/", other)
	w := httptest.NewRecorder()
	recv.server.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/boot/ipxe", nil))
	assert.Equal(t, http.StatusTeapot, w.Code)
	w = httptest.NewRecorder()
	recv.server.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/boot", strings.NewReader(body)))
	assert.True(t, w.Code == http.StatusNotFound || w.Code/100 == 3, "a hook can't be called boot: got %d", w.Code)
	w = httptest.NewRecorder()
	recv.server.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/shop", strings.NewReader(body)))
	assert.Equal(t, http.StatusUnauthorized, w.Code, "hooks still reach the hook server")
}
