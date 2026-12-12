package snapshot

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filippo.io/age"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/errdefs"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/version"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// chunkSize is the size of the data messages a snapshot is streamed in.
	chunkSize = 256 << 10
	// progressEvery is how often progress is reported.
	progressEvery = 2 * time.Second
	// manifestExt is the extension of a snapshot's manifest, beside it on the target.
	manifestExt = ".json"
	// timeLayout names snapshot files. It sorts by time.
	timeLayout = "20060102T150405Z"
)

// Server implements the Snapshots gRPC service.
type Server struct {
	pb.UnimplementedSnapshotsServer

	docker      Docker
	settings    settings
	machineID   func() string
	machineName func() string
	now         func() time.Time
	newStore    func(Target) (objectStore, error)

	// busy holds the volumes being snapshotted or restored: one at a time per volume.
	busy sync.Map
}

// NewServer returns the Snapshots service. machineID and machineName are read for every snapshot, since a machine
// gets them when it joins a cluster.
func NewServer(d Docker, s SettingsStore, machineID, machineName func() string) *Server {
	return &Server{
		docker:      d,
		settings:    settings{s},
		machineID:   machineID,
		machineName: machineName,
		now:         time.Now,
		newStore: func(t Target) (objectStore, error) {
			return newS3Store(t.S3)
		},
	}
}

func (s *Server) lock(vol string) (unlock func(), err error) {
	if _, busy := s.busy.LoadOrStore(vol, struct{}{}); busy {
		return nil, status.Errorf(codes.FailedPrecondition,
			"a snapshot or restore of volume %q is already running on this machine", vol)
	}
	return func() { s.busy.Delete(vol) }, nil
}

func (s *Server) store(ctx context.Context, target string) (objectStore, error) {
	t, err := s.settings.target(ctx, target)
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	st, err := s.newStore(t)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return st, nil
}

// eventSender sends on a gRPC stream from many goroutines.
type eventSender[T any] struct {
	mu   sync.Mutex
	send func(T) error
}

func (e *eventSender[T]) Send(ev T) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.send(ev)
}

// Snapshot takes a snapshot of a volume on this machine.
func (s *Server) Snapshot(req *pb.SnapshotRequest, stream pb.Snapshots_SnapshotServer) error {
	ctx := stream.Context()
	if req.Volume == "" {
		return status.Error(codes.InvalidArgument, "volume is required")
	}
	if req.Consistency != pb.SnapshotConsistency_STOP && req.Consistency != pb.SnapshotConsistency_LIVE {
		return status.Error(codes.InvalidArgument, "consistency must be STOP or LIVE")
	}
	unlock, err := s.lock(req.Volume)
	if err != nil {
		return err
	}
	defer unlock()

	out := &eventSender[*pb.SnapshotEvent]{send: stream.Send}
	logf := func(msg string) {
		slog.Info("Snapshot.", "volume", req.Volume, "msg", msg)
		_ = out.Send(&pb.SnapshotEvent{Event: &pb.SnapshotEvent_Log{Log: msg}})
	}

	vol, err := localVolume(ctx, s.docker, req.Volume)
	if err != nil {
		return volumeError(err)
	}
	recipient, err := s.settings.publicKey(ctx)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if recipient == nil {
		return status.Error(codes.FailedPrecondition,
			"the cluster has no snapshot public key: set one before taking snapshots")
	}

	created := s.now().UTC().Truncate(time.Second)
	m := &pb.SnapshotManifest{
		Volume:        req.Volume,
		MachineId:     s.machineID(),
		MachineName:   s.machineName(),
		Created:       timestamppb.New(created),
		Consistency:   req.Consistency,
		Recipient:     recipient.String(),
		UnpackVersion: version.String(),
		Format:        FormatVersion,
	}
	var st objectStore
	if req.Target != "" {
		if st, err = s.store(ctx, req.Target); err != nil {
			return err
		}
		m.Key = st.key(path.Join(m.MachineName, req.Volume, created.Format(timeLayout)+Extension))
	}

	all, err := mountingContainers(ctx, s.docker, req.Volume, false)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	m.Services = serviceNames(all)

	if req.Before != nil {
		if err = runHook(ctx, s.docker, req.Before.Container, req.Before.Command, req.Before.Timeout.AsDuration(),
			logf); err != nil {
			return status.Errorf(codes.Aborted, "before hook: %v", err)
		}
	}
	var stopped []container.Summary
	if req.Consistency == pb.SnapshotConsistency_STOP {
		running, err := mountingContainers(ctx, s.docker, req.Volume, true)
		if err != nil {
			return status.Error(codes.Internal, err.Error())
		}
		stopped, err = stopContainers(ctx, s.docker, running, logf)
		if err != nil {
			if serr := startContainers(s.docker, stopped, logf); serr != nil {
				logf(serr.Error())
			}
			return status.Error(codes.Internal, err.Error())
		}
	}
	// startStopped runs once, as soon as the volume has been read, or when the snapshot fails.
	var startErr error
	startStopped := sync.OnceFunc(func() {
		if len(stopped) > 0 {
			startErr = startContainers(s.docker, stopped, logf)
		}
	})
	defer startStopped()

	if req.Target != "" {
		logf("Uploading to " + req.Target + ": " + m.Key)
	}
	var (
		stats   packStats
		written atomic.Uint64
		sum     = sha256.New()
	)
	stopProgress := reportProgress(func() {
		_ = out.Send(&pb.SnapshotEvent{Event: &pb.SnapshotEvent_Progress{Progress: &pb.SnapshotProgress{
			ReadBytes: stats.ReadBytes.Load(), WrittenBytes: written.Load(),
		}}})
	})
	pr, pw := io.Pipe()
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		err := pack(gctx, vol.Mountpoint, recipient, io.MultiWriter(sum, counter{&written}, pw), &stats)
		startStopped()
		pw.CloseWithError(err)
		return err
	})
	g.Go(func() error {
		var err error
		if st != nil {
			err = st.put(gctx, m.Key, pr, "application/octet-stream")
		} else {
			err = streamData(pr, out)
		}
		pr.CloseWithError(err)
		return err
	})
	err = g.Wait()
	stopProgress()
	if err != nil {
		return status.Errorf(codes.Internal, "snapshot of %s: %v", req.Volume, err)
	}
	if startErr != nil {
		logf(startErr.Error())
	}

	m.Size = written.Load()
	m.Sha256 = hex.EncodeToString(sum.Sum(nil))
	m.VolumeBytes = stats.ReadBytes.Load()
	if req.After != nil {
		if err = runHook(ctx, s.docker, req.After.Container, req.After.Command, req.After.Timeout.AsDuration(),
			logf); err != nil {
			m.AfterHookError = err.Error()
			logf("After hook failed; the snapshot is kept: " + err.Error())
		}
	}
	if st != nil {
		b, err := manifestJSON(m)
		if err != nil {
			return status.Error(codes.Internal, err.Error())
		}
		if err = st.put(ctx, m.Key+manifestExt, bytes.NewReader(b), "application/json"); err != nil {
			return status.Errorf(codes.Internal, "write manifest: %v", err)
		}
	}
	logf(fmt.Sprintf("Done: %d bytes of files, a %d-byte snapshot", m.VolumeBytes, m.Size))
	if startErr != nil {
		_ = out.Send(&pb.SnapshotEvent{Event: &pb.SnapshotEvent_Result{Result: m}})
		return status.Errorf(codes.Internal, "the snapshot is saved, but containers didn't start again: %v", startErr)
	}
	return out.Send(&pb.SnapshotEvent{Event: &pb.SnapshotEvent_Result{Result: m}})
}

func streamData(r io.Reader, out *eventSender[*pb.SnapshotEvent]) error {
	buf := make([]byte, chunkSize)
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			// The message keeps the slice until it's sent, and Send copies it, so the buffer can be reused.
			if serr := out.Send(&pb.SnapshotEvent{Event: &pb.SnapshotEvent_Data{Data: buf[:n]}}); serr != nil {
				return serr
			}
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func reportProgress(send func()) (stop func()) {
	done := make(chan struct{})
	t := time.NewTicker(progressEvery)
	go func() {
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				send()
			}
		}
	}()
	return sync.OnceFunc(func() {
		close(done)
		send()
	})
}

type counter struct{ n *atomic.Uint64 }

func (c counter) Write(p []byte) (int, error) {
	c.n.Add(uint64(len(p)))
	return len(p), nil
}

// hashingReader hashes and counts what's read through it.
type hashingReader struct {
	r    io.Reader
	h    hash.Hash
	read atomic.Uint64
}

func (h *hashingReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	h.h.Write(p[:n])
	h.read.Add(uint64(n))
	return n, err
}

// Restore unpacks a snapshot into a new volume, or over an existing one.
func (s *Server) Restore(stream pb.Snapshots_RestoreServer) error {
	ctx := stream.Context()
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return status.Error(codes.InvalidArgument, "the first message must be the start")
	}
	if start.Volume == "" {
		return status.Error(codes.InvalidArgument, "volume is required")
	}
	identity, err := age.ParseX25519Identity(strings.TrimSpace(start.Identity))
	if err != nil {
		return status.Error(codes.InvalidArgument, "identity: not an age secret key")
	}
	unlock, err := s.lock(start.Volume)
	if err != nil {
		return err
	}
	defer unlock()

	out := &eventSender[*pb.RestoreEvent]{send: stream.Send}
	logf := func(msg string) {
		slog.Info("Restore.", "volume", start.Volume, "msg", msg)
		_ = out.Send(&pb.RestoreEvent{Event: &pb.RestoreEvent_Log{Log: msg}})
	}

	// The source: an object on a target, or the data messages that follow.
	var (
		src    io.Reader
		from   string
		expect = strings.ToLower(start.Sha256)
	)
	switch {
	case start.GetObject() != nil:
		ref := start.GetObject()
		st, err := s.store(ctx, ref.Target)
		if err != nil {
			return err
		}
		if !strings.HasSuffix(ref.Key, Extension) {
			return status.Errorf(codes.InvalidArgument, "%q isn't a snapshot file", ref.Key)
		}
		if expect == "" {
			if mf, err := readManifest(ctx, st, ref.Key+manifestExt); err == nil {
				expect = mf.Sha256
			}
		}
		obj, err := st.get(ctx, ref.Key)
		if errors.Is(err, errNotFound) {
			return status.Error(codes.NotFound, err.Error())
		}
		if err != nil {
			return status.Error(codes.Unavailable, err.Error())
		}
		defer obj.Close()
		src, from = obj, ref.Target+":"+ref.Key
		logf("Reading " + from)
	case start.GetStream():
		pr, pw := io.Pipe()
		go func() {
			for {
				msg, err := stream.Recv()
				if errors.Is(err, io.EOF) {
					pw.Close()
					return
				}
				if err != nil {
					pw.CloseWithError(err)
					return
				}
				if _, err = pw.Write(msg.GetData()); err != nil {
					return
				}
			}
		}()
		defer pr.Close()
		src, from = pr, "upload"
	default:
		return status.Error(codes.InvalidArgument, "the start needs a source: an object or a stream")
	}

	in := &hashingReader{r: src, h: sha256.New()}
	var written atomic.Uint64
	stopProgress := reportProgress(func() {
		_ = out.Send(&pb.RestoreEvent{Event: &pb.RestoreEvent_Progress{Progress: &pb.RestoreProgress{
			ReadBytes: in.read.Load(), WrittenBytes: written.Load(),
		}}})
	})
	defer stopProgress()

	// unpackInto unpacks the whole snapshot into dir, and checks its hash.
	unpackInto := func(dir string) error {
		if err := unpack(ctx, in, identity, dir, &written); err != nil {
			return err
		}
		// The archive can end before the stream does: read the rest so the hash covers the whole file.
		if _, err := io.Copy(io.Discard, in); err != nil {
			return err
		}
		if got := hex.EncodeToString(in.h.Sum(nil)); expect != "" && got != expect {
			return fmt.Errorf("the snapshot's SHA-256 is %s, expected %s", got, expect)
		}
		return nil
	}

	res := &pb.RestoreResult{Volume: start.Volume}
	if !start.Replace {
		if _, err = s.docker.VolumeInspect(ctx, start.Volume); err == nil {
			return status.Errorf(codes.AlreadyExists,
				"volume %q already exists: restore into a new name, or replace its contents", start.Volume)
		} else if !errdefs.IsNotFound(err) {
			return status.Error(codes.Internal, err.Error())
		}
		vol, err := s.createVolume(ctx, start.Volume, from)
		if err != nil {
			return err
		}
		logf("Created volume " + start.Volume)
		if err = unpackInto(vol.Mountpoint); err != nil {
			s.removeVolume(vol.Name, logf)
			return status.Errorf(codes.Internal, "restore: %v", err)
		}
		res.Created = true
	} else {
		orig, err := localVolume(ctx, s.docker, start.Volume)
		if err != nil {
			return volumeError(err)
		}
		tmpName := start.Volume + "-restore-" + randomSuffix()
		tmp, err := s.createVolume(ctx, tmpName, from)
		if err != nil {
			return err
		}
		// From here the temporary volume holds either the snapshot or, after the swap, the old contents.
		defer s.removeVolume(tmpName, logf)
		logf("Unpacking into " + tmpName + " first")
		if err = unpackInto(tmp.Mountpoint); err != nil {
			return status.Errorf(codes.Internal, "restore: %v; %s is unchanged", err, start.Volume)
		}
		running, err := mountingContainers(ctx, s.docker, start.Volume, true)
		if err != nil {
			return status.Error(codes.Internal, err.Error())
		}
		stopped, err := stopContainers(ctx, s.docker, running, logf)
		if err == nil {
			logf("Swapping the contents of " + start.Volume)
			err = swapDirs(orig.Mountpoint, tmp.Mountpoint)
		}
		if serr := startContainers(s.docker, stopped, logf); serr != nil {
			logf(serr.Error())
		}
		if err != nil {
			return status.Errorf(codes.Internal, "restore: %v; %s is unchanged", err, start.Volume)
		}
		for _, c := range stopped {
			res.RestartedContainers = append(res.RestartedContainers, containerName(c))
		}
	}
	stopProgress()
	res.VolumeBytes = written.Load()
	logf(fmt.Sprintf("Done: %d bytes of files in %s", res.VolumeBytes, start.Volume))
	return out.Send(&pb.RestoreEvent{Event: &pb.RestoreEvent_Result{Result: res}})
}

func (s *Server) createVolume(ctx context.Context, name, from string) (volume.Volume, error) {
	v, err := s.docker.VolumeCreate(ctx, volume.CreateOptions{
		Name: name, Driver: "local", Labels: map[string]string{LabelRestoredFrom: from},
	})
	if err != nil {
		return volume.Volume{}, status.Errorf(codes.Internal, "create volume %s: %v", name, err)
	}
	return v, nil
}

func (s *Server) removeVolume(name string, logf func(string)) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.docker.VolumeRemove(ctx, name, true); err != nil {
		logf(fmt.Sprintf("Couldn't remove volume %s: %v", name, err))
	}
}

// swapDirs swaps the contents of two directories on the same filesystem by renaming them. If it fails, both are as
// they were.
func swapDirs(a, b string) error {
	parked := a + ".unpack-swap"
	if err := os.Rename(a, parked); err != nil {
		return err
	}
	if err := os.Rename(b, a); err != nil {
		return errors.Join(err, os.Rename(parked, a))
	}
	if err := os.Rename(parked, b); err != nil {
		// a holds the new contents already; put everything back.
		return errors.Join(err, os.Rename(a, b), os.Rename(parked, a))
	}
	return nil
}

func randomSuffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func volumeError(err error) error {
	if errdefs.IsNotFound(err) {
		return status.Error(codes.NotFound, err.Error())
	}
	return status.Error(codes.FailedPrecondition, err.Error())
}

// manifestJSON writes a manifest with stable formatting: protojson varies its whitespace on purpose.
func manifestJSON(m *pb.SnapshotManifest) ([]byte, error) {
	b, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
	if err != nil {
		return nil, err
	}
	var compact, out bytes.Buffer
	if err = json.Compact(&compact, b); err != nil {
		return nil, err
	}
	if err = json.Indent(&out, compact.Bytes(), "", "  "); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}

func readManifest(ctx context.Context, st objectStore, key string) (*pb.SnapshotManifest, error) {
	r, err := st.get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil {
		return nil, err
	}
	m := &pb.SnapshotManifest{}
	if err = (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", key, err)
	}
	return m, nil
}

// ListSnapshots lists the snapshots on a target, newest first.
func (s *Server) ListSnapshots(ctx context.Context, req *pb.ListSnapshotsRequest) (*pb.ListSnapshotsResponse, error) {
	st, err := s.store(ctx, req.Target)
	if err != nil {
		return nil, err
	}
	prefix := st.key("")
	if prefix != "" {
		prefix += "/"
	}
	if req.Machine != "" {
		prefix += req.Machine + "/"
		if req.Volume != "" {
			prefix += req.Volume + "/"
		}
	}
	keys, err := st.list(ctx, prefix)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	resp := &pb.ListSnapshotsResponse{}
	for _, k := range keys {
		if !strings.HasSuffix(k, Extension+manifestExt) {
			continue
		}
		m, err := readManifest(ctx, st, k)
		if err != nil {
			slog.Warn("Skipping a snapshot manifest.", "key", k, "err", err)
			continue
		}
		if req.Volume != "" && m.Volume != req.Volume {
			continue
		}
		m.Key = strings.TrimSuffix(k, manifestExt)
		resp.Snapshots = append(resp.Snapshots, m)
	}
	slices.SortFunc(resp.Snapshots, func(a, b *pb.SnapshotManifest) int {
		return b.Created.AsTime().Compare(a.Created.AsTime())
	})
	return resp, nil
}

// DeleteSnapshot deletes a snapshot and its manifest.
func (s *Server) DeleteSnapshot(ctx context.Context, req *pb.DeleteSnapshotRequest) (*emptypb.Empty, error) {
	ref := req.GetSnapshot()
	if ref == nil || !strings.HasSuffix(ref.Key, Extension) {
		return nil, status.Error(codes.InvalidArgument, "give the key of a snapshot file")
	}
	st, err := s.store(ctx, ref.Target)
	if err != nil {
		return nil, err
	}
	if err = st.remove(ctx, ref.Key); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	if err = st.remove(ctx, ref.Key+manifestExt); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return &emptypb.Empty{}, nil
}

// GetSettings returns the public key and the targets, without their secrets.
func (s *Server) GetSettings(ctx context.Context, _ *emptypb.Empty) (*pb.SnapshotSettings, error) {
	key, err := s.settings.publicKey(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	targets, err := s.settings.targets(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	resp := &pb.SnapshotSettings{}
	if key != nil {
		resp.PublicKey = key.String()
	}
	for _, t := range targets {
		resp.Targets = append(resp.Targets, targetToProto(t, false))
	}
	return resp, nil
}

// SetPublicKey sets the key every machine encrypts snapshots to.
func (s *Server) SetPublicKey(ctx context.Context, req *pb.SetSnapshotPublicKeyRequest) (*emptypb.Empty, error) {
	if err := s.settings.setPublicKey(ctx, req.PublicKey); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &emptypb.Empty{}, nil
}

// PutTarget adds or replaces a target.
func (s *Server) PutTarget(ctx context.Context, req *pb.SnapshotTarget) (*emptypb.Empty, error) {
	if err := s.settings.putTarget(ctx, targetFromProto(req)); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &emptypb.Empty{}, nil
}

// DeleteTarget removes a target.
func (s *Server) DeleteTarget(ctx context.Context, req *pb.DeleteSnapshotTargetRequest) (*emptypb.Empty, error) {
	if err := s.settings.deleteTarget(ctx, req.Name); err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	return &emptypb.Empty{}, nil
}

func targetToProto(t Target, withSecret bool) *pb.SnapshotTarget {
	p := &pb.SnapshotTarget{Name: t.Name}
	if t.S3 != nil {
		s3 := &pb.S3Target{
			Endpoint: t.S3.Endpoint, Region: t.S3.Region, Bucket: t.S3.Bucket, Prefix: t.S3.Prefix,
			AccessKeyId: t.S3.AccessKeyID, HasSecret: t.S3.SecretAccessKey != "", Insecure: t.S3.Insecure,
		}
		if withSecret {
			s3.SecretAccessKey = t.S3.SecretAccessKey
		}
		p.Kind = &pb.SnapshotTarget_S3{S3: s3}
	}
	return p
}

func targetFromProto(p *pb.SnapshotTarget) Target {
	t := Target{Name: p.Name}
	if s3 := p.GetS3(); s3 != nil {
		t.S3 = &S3Config{
			Endpoint: s3.Endpoint, Region: s3.Region, Bucket: s3.Bucket, Prefix: s3.Prefix,
			AccessKeyID: s3.AccessKeyId, SecretAccessKey: s3.SecretAccessKey, Insecure: s3.Insecure,
		}
	}
	return t
}
