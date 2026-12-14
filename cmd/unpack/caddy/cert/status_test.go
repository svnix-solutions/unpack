package cert

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/svnix-solutions/unpack/api/pb"
)

func TestPrintStatus(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	machines := []*pb.MachineCertificateStatus{
		{
			Metadata: &pb.Metadata{MachineName: "node-2"},
			Hostnames: []*pb.HostnameCertificate{{
				Hostname: "b.example.com",
				Served: &pb.ServedCertificate{Issuer: "Pebble", Sha256: "0123456789abcdef",
					NotAfter: timestamppb.New(now.Add(90 * 24 * time.Hour))},
				LastAttempt: &pb.CertificateAttempt{Time: timestamppb.New(now.Add(-time.Hour)), Succeeded: true},
			}},
		},
		{
			Metadata: &pb.Metadata{MachineName: "node-1"},
			Hostnames: []*pb.HostnameCertificate{{
				Hostname:   "b.example.com",
				ServeError: "remote error: tls: internal error",
				LastAttempt: &pb.CertificateAttempt{Time: timestamppb.New(now.Add(-5 * time.Minute)),
					Error: "connection refused", NextRetry: timestamppb.New(now.Add(2 * time.Minute))},
			}},
		},
		{Metadata: &pb.Metadata{MachineName: "node-3"}, Unavailable: "Caddy isn't running on this machine"},
		{Metadata: &pb.Metadata{MachineName: "node-4", Error: "unreachable"}},
	}

	var out bytes.Buffer
	require.NoError(t, printStatus(&out, machines, "", now))
	s := out.String()
	assert.Contains(t, s, "0123456789ab")
	assert.Contains(t, s, "2027-03-14 (3 months)")
	assert.Contains(t, s, "obtain succeeded about an hour ago")
	assert.Contains(t, s, "obtain failed 5 minutes ago, retrying in 2 minutes: connection refused")
	assert.Contains(t, s, "no: remote error: tls: internal error")
	assert.Contains(t, s, "Caddy isn't running on this machine")
	assert.Contains(t, s, "unreachable")
	assert.Less(t, bytes.Index(out.Bytes(), []byte("node-1")), bytes.Index(out.Bytes(), []byte("node-2")))

	out.Reset()
	require.NoError(t, printStatus(&out, machines, "json", now))
	var rows []statusRow
	require.NoError(t, json.Unmarshal(out.Bytes(), &rows))
	require.Len(t, rows, 4)
	assert.Equal(t, "node-1", rows[2].Machine)
	assert.Equal(t, now.Add(2*time.Minute), *rows[2].LastAttempt.NextRetry)
	assert.Equal(t, "0123456789abcdef", rows[3].Served.SHA256)

	out.Reset()
	require.NoError(t, printStatus(&out, nil, "json", now))
	assert.Equal(t, "[]\n", out.String())
}
