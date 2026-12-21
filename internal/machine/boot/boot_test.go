package boot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Masterminds/semver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"github.com/svnix-solutions/unpack/internal/machine/store/storetest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const sum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type fixture struct {
	s        *Server
	kv       *storetest.Keyspace
	mu       sync.Mutex
	keys     map[string][]*pb.JoinKey // per machine
	keysErr  error
	hostname string
	clock    time.Time
	sums     int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		kv:       storetest.NewKeyspace(),
		hostname: "boot.example.com",
		clock:    time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
		keys: map[string][]*pb.JoinKey{"m1": {{
			Id: "k1", Uses: 1, Expires: timestamppb.New(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)),
		}}},
	}
	f.s = NewServer(f.kv,
		func(context.Context) (string, error) { return f.hostname, nil },
		func(_ context.Context, machine string) ([]*pb.JoinKey, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.keys[machine], f.keysErr
		},
		func(_ context.Context, v *semver.Version, name string) (string, error) {
			f.sums++
			if name != "unpack-1.2.0-arm64.raw" && name != "unpack-1.2.0-amd64.raw" {
				return "", errors.New("not in the release")
			}
			return sum, nil
		},
		"https://releases.example.com")
	f.s.now = func() time.Time { return f.clock }
	return f
}

func (f *fixture) create(t *testing.T, change func(*pb.CreateInstallCodeRequest)) *pb.CreateInstallCodeResponse {
	t.Helper()
	req := &pb.CreateInstallCodeRequest{
		JoinString: "https://203.0.113.1:8443#PIN.SECRET", JoinMachineId: "m1", JoinKeyId: "k1",
		Cluster: "prod", Version: "1.2.0", Ttl: durationpb.New(24 * time.Hour),
	}
	if change != nil {
		change(req)
	}
	resp, err := f.s.CreateInstallCode(context.Background(), req)
	require.NoError(t, err)
	return resp
}

func (f *fixture) get(path, from string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Header.Set("X-Forwarded-For", from)
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, r)
	return w
}

func (f *fixture) post(path, from string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-Forwarded-For", from)
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, r)
	return w
}

func (f *fixture) list(t *testing.T) []*pb.InstallCode {
	t.Helper()
	resp, err := f.s.ListInstallCodes(context.Background(), &emptypb.Empty{})
	require.NoError(t, err)
	return resp.Codes
}

func TestCodes(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		c := NewCode()
		require.Regexp(t, `^[A-HJ-NP-Z2-9]{4}-[A-HJ-NP-Z2-9]{4}$`, c)
		seen[c] = true
		assert.Equal(t, c, Normalize(strings.ToLower(strings.ReplaceAll(c, "-", " "))))
	}
	assert.Greater(t, len(seen), 195)
	for _, bad := range []string{"", "K7QM-2XR", "K7QM-2XRDD", "K7QM-2XR0", "K7QM-2XRI", "K7QM_2XRD"} {
		assert.Empty(t, Normalize(bad), bad)
	}
}

func TestCreate(t *testing.T) {
	f := newFixture(t)
	resp := f.create(t, func(r *pb.CreateInstallCodeRequest) { r.Name = "node-4"; r.SshKey = "ssh-ed25519 AAAA me" })
	assert.Equal(t, "boot.example.com", resp.Hostname)
	assert.NotEmpty(t, Normalize(resp.Value))
	c := resp.Code
	assert.Equal(t, StateWaiting, c.State)
	assert.Equal(t, "stable", c.Channel)
	assert.Equal(t, int32(1), c.Uses)
	assert.Equal(t, f.clock.Add(24*time.Hour), c.Expires.AsTime())

	// Kept under the code's hash, so the code itself isn't stored.
	recs, err := f.kv.List(context.Background(), CodePrefix, storeListAll)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	assert.Equal(t, codeKey(resp.Value), recs[0].Key)
	assert.NotContains(t, string(recs[0].Value), resp.Value)
	assert.Contains(t, string(recs[0].Value), "PIN.SECRET", "the join string is kept until the code is spent")

	list := f.list(t)
	require.Len(t, list, 1)
	assert.Equal(t, c.Id, list[0].Id)
	assert.Equal(t, "node-4", list[0].Name)
}

func TestCreateRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*pb.CreateInstallCodeRequest)
		code   codes.Code
	}{
		"no join string":     {func(r *pb.CreateInstallCodeRequest) { r.JoinString = "" }, codes.InvalidArgument},
		"no join key":        {func(r *pb.CreateInstallCodeRequest) { r.JoinKeyId = "" }, codes.InvalidArgument},
		"too many uses":      {func(r *pb.CreateInstallCodeRequest) { r.Uses = 101 }, codes.InvalidArgument},
		"too long":           {func(r *pb.CreateInstallCodeRequest) { r.Ttl = durationpb.New(31 * 24 * time.Hour) }, codes.InvalidArgument},
		"name with uses":     {func(r *pb.CreateInstallCodeRequest) { r.Name = "a"; r.Uses = 2 }, codes.InvalidArgument},
		"bad name":           {func(r *pb.CreateInstallCodeRequest) { r.Name = "Node_4" }, codes.InvalidArgument},
		"bad channel":        {func(r *pb.CreateInstallCodeRequest) { r.Channel = "edge" }, codes.InvalidArgument},
		"bad key":            {func(r *pb.CreateInstallCodeRequest) { r.SshKey = "not a key" }, codes.InvalidArgument},
		"bad disk":           {func(r *pb.CreateInstallCodeRequest) { r.Disk = "sda" }, codes.InvalidArgument},
		"wipe without disk":  {func(r *pb.CreateInstallCodeRequest) { r.Wipe = true }, codes.InvalidArgument},
		"bad version":        {func(r *pb.CreateInstallCodeRequest) { r.Version = "latest" }, codes.InvalidArgument},
		"bad merge":          {func(r *pb.CreateInstallCodeRequest) { r.MergeIgnition = []byte("x") }, codes.InvalidArgument},
		"two-line cluster":   {func(r *pb.CreateInstallCodeRequest) { r.Cluster = "a\nb" }, codes.InvalidArgument},
		"no hook hostname":   {nil, codes.FailedPrecondition},
		"prerelease version": {func(r *pb.CreateInstallCodeRequest) { r.Version = "1.3.0-rc.1" }, codes.InvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if tc.change == nil {
				f.hostname = ""
			}
			req := &pb.CreateInstallCodeRequest{
				JoinString: "https://h:8443#P.S", JoinMachineId: "m1", JoinKeyId: "k1", Version: "1.2.0",
			}
			if tc.change != nil {
				tc.change(req)
			}
			_, err := f.s.CreateInstallCode(context.Background(), req)
			assert.Equal(t, tc.code, status.Code(err), err)
		})
	}
}

func TestBootFiles(t *testing.T) {
	f := newFixture(t)
	resp := f.create(t, func(r *pb.CreateInstallCodeRequest) { r.Name = "node-4"; r.Disk = "/dev/vda"; r.Wipe = true })

	w := f.get("/boot/ipxe?code="+strings.ToLower(resp.Value), "198.51.100.7")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "unpack.boot=https://boot.example.com unpack.code="+resp.Value)
	w = f.get("/boot/ipxe", "198.51.100.7")
	require.Equal(t, http.StatusOK, w.Code)
	assert.NotContains(t, w.Body.String(), "unpack.code")

	w = f.get("/boot/installer.ign", "198.51.100.7")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "unpack-installer.service")

	w = f.get("/boot/config?arch=arm64&code="+resp.Value, "198.51.100.7")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "prod", w.Header().Get("X-Unpack-Cluster"))
	assert.Equal(t, "node-4", w.Header().Get("X-Unpack-Name"))
	assert.Equal(t, "stable", w.Header().Get("X-Unpack-Channel"))
	assert.Equal(t, "/dev/vda", w.Header().Get("X-Unpack-Disk"))
	assert.Equal(t, "true", w.Header().Get("X-Unpack-Wipe"))
	cfg := w.Body.String()
	assert.Contains(t, cfg, "https://releases.example.com/download/v1.2.0/unpack-1.2.0-arm64.raw")
	assert.Contains(t, cfg, "sha256-"+sum)
	assert.Contains(t, cfg, base64.StdEncoding.EncodeToString([]byte("https://203.0.113.1:8443#PIN.SECRET")))
	assert.True(t, json.Valid(w.Body.Bytes()))

	f.get("/boot/config?arch=amd64&code="+resp.Value, "198.51.100.7")
	f.get("/boot/config?arch=amd64&code="+resp.Value, "198.51.100.7")
	assert.Equal(t, 2, f.sums, "checksums are cached per version and file")

	w = f.post("/boot/report?code="+resp.Value, "198.51.100.7",
		url.Values{"state": {"failed"}, "message": {"/dev/vda isn't empty\nand more"}})
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
	list := f.list(t)
	require.Len(t, list, 1)
	assert.Equal(t, StateInstalling, list[0].State)
	assert.Equal(t, "198.51.100.7", list[0].FetchedFrom)
	assert.Equal(t, "failed", list[0].Report)
	assert.Equal(t, "/dev/vda isn't empty and more", list[0].ReportMessage)

	for path, code := range map[string]int{
		"/boot/config?arch=riscv&code=" + resp.Value: http.StatusBadRequest,
		"/boot/nothing":                   http.StatusNotFound,
		"/boot/report?code=" + resp.Value: http.StatusMethodNotAllowed,
	} {
		assert.Equal(t, code, f.get(path, "198.51.100.7").Code, path)
	}
	w = f.post("/boot/report?code="+resp.Value, "198.51.100.7", url.Values{"state": {"done"}})
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestWrongCodesLimited(t *testing.T) {
	f := newFixture(t)
	resp := f.create(t, nil)
	for i := range MaxWrongCodes {
		w := f.get("/boot/config?arch=amd64&code=AAAA-AAA"+string(Alphabet[i]), "198.51.100.9")
		require.Equal(t, http.StatusNotFound, w.Code)
	}
	w := f.get("/boot/config?arch=amd64&code="+resp.Value, "198.51.100.9")
	assert.Equal(t, http.StatusTooManyRequests, w.Code, "even the right code, once limited")
	w = f.get("/boot/ipxe?code=nonsense", "198.51.100.9")
	assert.Equal(t, http.StatusTooManyRequests, w.Code)

	w = f.get("/boot/config?arch=amd64&code="+resp.Value, "198.51.100.10")
	assert.Equal(t, http.StatusOK, w.Code, "other addresses aren't limited")

	f.clock = f.clock.Add(WrongCodeWindow)
	w = f.get("/boot/config?arch=amd64&code="+resp.Value, "198.51.100.9")
	assert.Equal(t, http.StatusOK, w.Code, "after an hour")
}

func TestSpentCodes(t *testing.T) {
	t.Run("used up", func(t *testing.T) {
		f := newFixture(t)
		resp := f.create(t, nil)
		f.keys["m1"][0].MachineIds = []string{"new-machine"}
		w := f.get("/boot/config?arch=amd64&code="+resp.Value, "198.51.100.7")
		assert.Equal(t, http.StatusGone, w.Code)
		list := f.list(t)
		assert.Equal(t, StateJoined, list[0].State)
		assert.Equal(t, []string{"new-machine"}, list[0].MachineIds)
		assertCleared(t, f)
		assert.Equal(t, http.StatusGone, f.get("/boot/ipxe?code="+resp.Value, "198.51.100.7").Code)
	})
	t.Run("several uses", func(t *testing.T) {
		f := newFixture(t)
		f.keys["m1"][0].Uses = 2
		resp := f.create(t, func(r *pb.CreateInstallCodeRequest) { r.Uses = 2 })
		f.keys["m1"][0].MachineIds = []string{"a"}
		assert.Equal(t, http.StatusOK, f.get("/boot/config?arch=amd64&code="+resp.Value, "198.51.100.7").Code)
		assert.Equal(t, StateJoined, f.list(t)[0].State)
		f.keys["m1"][0].MachineIds = []string{"a", "b"}
		assert.Equal(t, StateUsedUp, f.list(t)[0].State)
		assertCleared(t, f)
	})
	t.Run("expired", func(t *testing.T) {
		f := newFixture(t)
		resp := f.create(t, nil)
		f.clock = f.clock.Add(24 * time.Hour)
		f.s.clearExpired(context.Background())
		assertCleared(t, f)
		assert.Equal(t, http.StatusGone, f.get("/boot/config?arch=amd64&code="+resp.Value, "198.51.100.7").Code)
		assert.Equal(t, StateExpired, f.list(t)[0].State)
	})
	t.Run("revoked key", func(t *testing.T) {
		f := newFixture(t)
		resp := f.create(t, nil)
		f.keys["m1"] = nil
		assert.Equal(t, http.StatusNotFound, f.get("/boot/config?arch=amd64&code="+resp.Value, "198.51.100.7").Code)
		assert.Equal(t, StateRevoked, f.list(t)[0].State)
		assertCleared(t, f)
	})
	t.Run("join service unreachable", func(t *testing.T) {
		f := newFixture(t)
		resp := f.create(t, nil)
		f.keysErr = errors.New("machine down")
		assert.Equal(t, http.StatusServiceUnavailable,
			f.get("/boot/config?arch=amd64&code="+resp.Value, "198.51.100.7").Code)
		assert.Equal(t, StateUnknown, f.list(t)[0].State)
		f.keysErr = nil
		assert.Equal(t, http.StatusOK, f.get("/boot/config?arch=amd64&code="+resp.Value, "198.51.100.7").Code)
	})
}

func assertCleared(t *testing.T, f *fixture) {
	t.Helper()
	recs, err := f.kv.List(context.Background(), CodePrefix, storeListAll)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	assert.NotContains(t, string(recs[0].Value), "PIN.SECRET", "the join string is cleared once spent")
}

func TestDelete(t *testing.T) {
	f := newFixture(t)
	resp := f.create(t, nil)
	_, err := f.s.DeleteInstallCode(context.Background(), &pb.DeleteInstallCodeRequest{Id: "nope"})
	assert.Equal(t, codes.NotFound, status.Code(err))
	_, err = f.s.DeleteInstallCode(context.Background(), &pb.DeleteInstallCodeRequest{Id: resp.Code.Id})
	require.NoError(t, err)
	assert.Empty(t, f.list(t))
	assert.Equal(t, http.StatusNotFound, f.get("/boot/config?arch=amd64&code="+resp.Value, "198.51.100.7").Code)
}

var storeListAll = store.KeyspaceListOptions{}
