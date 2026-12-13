package alert

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/alert"
)

func TestApplyRule(t *testing.T) {
	s := alert.DefaultSettings()
	require.NoError(t, applyRule(s, "cpu", []string{"percent=95%", "for=15m"}))
	assert.Equal(t, 95.0, s.Cpu.Percent)
	assert.Equal(t, int64(900), s.Cpu.ForSeconds)

	require.NoError(t, applyRule(s, "restart_loop", []string{"off", "restarts=5", "window=30m"}))
	assert.False(t, s.RestartLoop.Enabled)
	assert.Equal(t, int32(5), s.RestartLoop.Restarts)
	assert.Equal(t, int64(1800), s.RestartLoop.WindowSeconds)

	require.NoError(t, applyRule(s, "deploy_failed", []string{"off"}))
	assert.False(t, s.DeployFailed.Enabled)

	assert.ErrorContains(t, applyRule(s, "nope", []string{"on"}), "unknown rule")
	assert.ErrorContains(t, applyRule(s, "disk", []string{"percent=3"}), "unknown setting")
	assert.ErrorContains(t, applyRule(s, "cpu", []string{"for=soon"}), "for:")
}

func TestDeliveries(t *testing.T) {
	sent, pending, failed := pb.AlertNotification_DELIVERY_SENT, pb.AlertNotification_DELIVERY_PENDING,
		pb.AlertNotification_DELIVERY_FAILED
	a := &pb.Alert{Notifications: []*pb.AlertNotification{
		{Channel: "hook", Status: sent}, {Channel: "mail", Status: sent},
		{Channel: "hook", Status: sent}, {Channel: "mail", Status: pending},
		{Channel: "page", Status: failed}, {Channel: "page", Status: sent},
	}}
	assert.Equal(t, "hook sent, mail pending, page failed", deliveries(a))
	assert.Equal(t, "-", deliveries(&pb.Alert{}))
}
