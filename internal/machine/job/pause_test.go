package job

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestPausedJobsDontRunOnSchedule(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.clock.set(at(10, 0).Add(30 * time.Second))
	e.put(t, jobSpec("backup", "* * * * *"), "m1-id")

	j, err := e.srv.PauseJob(ctx, &pb.PauseJobRequest{Name: "backup", Paused: true})
	require.NoError(t, err)
	assert.True(t, j.Paused)

	e.clock.set(at(10, 5).Add(5 * time.Second))
	e.check(t)
	assert.Empty(t, e.runs(t, "backup"), "paused")

	// Deploying it again keeps it paused.
	j = e.put(t, withSchedule(jobSpec("backup", "* * * * *"), "*/2 * * * *"), "m1-id")
	assert.True(t, j.Paused)
	list, err := e.srv.ListJobs(ctx, nil)
	require.NoError(t, err)
	require.Len(t, list.Jobs, 1)
	assert.True(t, list.Jobs[0].Paused)

	// Run now still works.
	_, err = e.srv.RunJob(ctx, &pb.RunJobRequest{JobName: "backup"})
	require.NoError(t, err)
	e.srv.wg.Wait()
	require.Len(t, e.runs(t, "backup"), 1)

	// Unpausing doesn't catch up the runs missed while paused.
	e.clock.set(at(10, 7).Add(5 * time.Second))
	j, err = e.srv.PauseJob(ctx, &pb.PauseJobRequest{Name: "backup"})
	require.NoError(t, err)
	assert.False(t, j.Paused)
	e.check(t)
	assert.Len(t, e.runs(t, "backup"), 1)

	e.clock.set(at(10, 8).Add(5 * time.Second))
	e.check(t)
	assert.Len(t, e.runs(t, "backup"), 2, "due again at 10:08")

	_, err = e.srv.PauseJob(ctx, &pb.PauseJobRequest{Name: "nope", Paused: true})
	assert.Equal(t, codes.NotFound, status.Code(err))
}
