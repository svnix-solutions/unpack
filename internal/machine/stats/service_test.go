package stats

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type memSettings struct {
	values map[string][]byte
	err    error
}

func (m *memSettings) Get(_ context.Context, key string) (store.Record, error) {
	if m.err != nil {
		return store.Record{}, m.err
	}
	v, ok := m.values[key]
	if !ok {
		return store.Record{}, store.ErrKeyNotFound
	}
	return store.Record{Key: key, Value: v}, nil
}

func (m *memSettings) Put(_ context.Context, key string, value []byte) error {
	if m.err != nil {
		return m.err
	}
	m.values[key] = value
	return nil
}

func TestRetentionValidate(t *testing.T) {
	assert.NoError(t, DefaultRetention.Validate())
	assert.NoError(t, Retention{Samples: time.Hour, Minutes: day}.Validate())
	assert.NoError(t, Retention{Samples: day, Minutes: 30 * day}.Validate())
	for _, r := range []Retention{
		{Samples: 59 * time.Minute, Minutes: day},
		{Samples: day + time.Second, Minutes: 2 * day},
		{Samples: time.Hour, Minutes: day - time.Second},
		{Samples: time.Hour, Minutes: 31 * day},
	} {
		assert.Error(t, r.Validate(), "%+v", r)
	}
}

func TestServiceRetention(t *testing.T) {
	ctx := context.Background()
	settings := &memSettings{values: map[string][]byte{}}
	s := NewService(nil, nil, settings)

	got, err := s.GetRetention(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Equal(t, &pb.MetricsRetention{SamplesSeconds: 6 * 3600, MinutesSeconds: 7 * 86400}, got)

	_, err = s.SetRetention(ctx, &pb.MetricsRetention{SamplesSeconds: 60, MinutesSeconds: 86400})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	want := &pb.MetricsRetention{SamplesSeconds: 2 * 3600, MinutesSeconds: 14 * 86400}
	got, err = s.SetRetention(ctx, want)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	// It applies here at once.
	assert.Equal(t, Retention{Samples: 2 * time.Hour, Minutes: 14 * day}, s.Retention())
	assert.JSONEq(t, `{"samples_seconds":7200,"minutes_seconds":1209600}`, string(settings.values[RetentionKey]))

	// Another machine reads it from the cluster store on its next refresh.
	other := NewService(nil, nil, settings)
	assert.Equal(t, DefaultRetention, other.Retention())
	other.refreshRetention(ctx)
	assert.Equal(t, Retention{Samples: 2 * time.Hour, Minutes: 14 * day}, other.Retention())

	// While the store is unreachable, it keeps what it had.
	settings.err = errors.New("corrosion down")
	other.refreshRetention(ctx)
	assert.Equal(t, Retention{Samples: 2 * time.Hour, Minutes: 14 * day}, other.Retention())
	_, err = other.GetRetention(ctx, &emptypb.Empty{})
	assert.Equal(t, codes.Unavailable, status.Code(err))
	_, err = other.SetRetention(ctx, want)
	assert.Equal(t, codes.Unavailable, status.Code(err))
}

func TestServiceCurrentAndQuery(t *testing.T) {
	ctx := context.Background()
	h := newHost(t, true)
	h.counters(1, 1, 0, 0, 0, 0)
	clock := time.Now().Add(-time.Minute).Truncate(time.Second)
	c := newTestCollector(h, nil, &clock)
	db := openTestDB(t)
	s := NewService(c, db, nil)

	cur, err := s.Current(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	require.Len(t, cur.Messages, 1)
	assert.Nil(t, cur.Messages[0].Time, "no sample yet")

	s.sample(ctx)
	clock = clock.Add(15 * time.Second)
	h.counters(3, 3, 0, 0, 0, 0)
	s.sample(ctx)

	cur, err = s.Current(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	m := cur.Messages[0]
	assert.Equal(t, clock.Unix(), m.Time.AsTime().Unix())
	assert.Equal(t, "Docker isn't configured", m.ContainersUnavailable)
	var machine *pb.EntityMetrics
	for _, e := range m.Entities {
		if e.Entity.Kind == pb.MetricsEntity_MACHINE {
			machine = e
		}
	}
	require.NotNil(t, machine)
	assert.Equal(t, MachineEntityID, machine.Entity.Id)
	assert.Equal(t, 1.0, machine.Values[CPUUsed])

	// A recent start reads samples; one before the sample window reads minutes.
	resp, err := s.Query(ctx, &pb.QueryMetricsRequest{
		Start: timestamppb.New(time.Now().Add(-time.Hour)), EntityIds: []string{MachineEntityID},
		Metrics: []string{CPUUsed, CPUCount},
	})
	require.NoError(t, err)
	got := resp.Messages[0]
	assert.Equal(t, pb.QueryMetricsRequest_SAMPLES, got.Resolution)
	require.Len(t, got.Series, 1)
	assert.Len(t, got.Series[0].Times, 2)
	assert.Equal(t, []float64{2, 2}, got.Series[0].Columns[1].Values)

	resp, err = s.Query(ctx, &pb.QueryMetricsRequest{Start: timestamppb.New(time.Now().Add(-7 * time.Hour))})
	require.NoError(t, err)
	assert.Equal(t, pb.QueryMetricsRequest_MINUTES, resp.Messages[0].Resolution)

	for _, req := range []*pb.QueryMetricsRequest{
		{},
		{Start: timestamppb.Now(), End: timestamppb.New(time.Now().Add(-time.Hour))},
		{Start: timestamppb.New(time.Now().Add(-time.Hour)), Metrics: []string{"bogus"}},
	} {
		_, err = s.Query(ctx, req)
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "%v", req)
	}
}
