package machine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/clusterkey"
	"github.com/svnix-solutions/unpack/internal/grpcversion"
	"github.com/svnix-solutions/unpack/internal/machine/constants"
	"github.com/svnix-solutions/unpack/internal/machine/sealing"
	"github.com/svnix-solutions/unpack/internal/machine/secrets"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	// clusterKeyRetry is how often a machine without the cluster key asks the other machines for it.
	clusterKeyRetry = 15 * time.Second
	// clusterKeyRepublish is how often a machine records again that it holds the key, in case the record was lost,
	// and how often the leader checks for credentials stored unsealed.
	clusterKeyRepublish   = 10 * time.Minute
	clusterKeyCallTimeout = 10 * time.Second
)

// ClusterKey returns the cluster key to another machine of the cluster.
func (m *Machine) ClusterKey(context.Context, *emptypb.Empty) (*pb.ClusterKeyResponse, error) {
	k, err := m.clusterKey.Get()
	if err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	return &pb.ClusterKeyResponse{Id: k.ID, Key: k.Bytes}, nil
}

// createClusterKey creates the key for a new cluster.
func (m *Machine) createClusterKey() error {
	k, err := clusterkey.Generate()
	if err != nil {
		return fmt.Errorf("generate cluster key: %w", err)
	}
	if err = clusterkey.Save(m.config.DataDir, k); err != nil {
		return err
	}
	m.clusterKey.Set(k)
	slog.Info("Created the cluster key.", "key_id", k.ID)
	return nil
}

// runClusterKey makes sure this machine holds the cluster key and records it. A machine that joined a cluster asks
// the other machines for the key. In a cluster that has no key yet, because it was created before keys existed, the
// up machine with the lowest ID creates it once no machine reports having one.
func (m *Machine) runClusterKey(ctx context.Context) error {
	if k, err := clusterkey.Load(m.config.DataDir); err == nil {
		m.clusterKey.Set(k)
	} else if !errors.Is(err, clusterkey.ErrNoKey) {
		slog.Error("Can't read the cluster key file.", "err", err)
	}

	select {
	case <-ctx.Done():
		return nil
	case <-m.clusterReady:
	}

	lastErr := ""
	logErr := func(msg string, err error) {
		if err != nil && err.Error() != lastErr {
			slog.Warn(msg, "err", err)
		}
		if err == nil {
			lastErr = ""
		} else {
			lastErr = err.Error()
		}
	}

	var published, migrated time.Time
	for {
		if _, err := m.clusterKey.Get(); err != nil {
			logErr("Can't get the cluster key yet.", m.obtainClusterKey(ctx))
		}
		if _, err := m.clusterKey.Get(); err == nil && time.Since(published) > clusterKeyRepublish {
			if err = m.sealing.Publish(ctx); err == nil {
				published = time.Now()
			}
			logErr("Can't record that this machine holds the cluster key.", err)
		}
		if !published.IsZero() && time.Since(migrated) > clusterKeyRepublish {
			done, err := m.migrateSealed(ctx)
			if done {
				migrated = time.Now()
			}
			logErr("Can't seal the credentials stored before the cluster key.", err)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(clusterKeyRetry):
		}
	}
}

// migrateSealed seals the credentials stored before every machine held the cluster key. Only the up machine with the
// lowest ID does it. It reports whether there's nothing left to do for now.
func (m *Machine) migrateSealed(ctx context.Context) (bool, error) {
	st, err := m.sealing.Status(ctx)
	if err != nil || !st.Ready {
		return false, err
	}
	resp, err := m.cluster.ListMachines(ctx, nil)
	if err != nil {
		return false, err
	}
	leader := ""
	for _, mm := range resp.Machines {
		if mm.Machine != nil && mm.State == pb.MachineMember_UP && (leader == "" || mm.Machine.Id < leader) {
			leader = mm.Machine.Id
		}
	}
	if leader != m.state.ID {
		return true, nil
	}
	total := 0
	for _, ks := range m.sealedStores {
		n, err := ks.Migrate(ctx)
		total += n
		if err != nil {
			return false, err
		}
	}
	if total > 0 {
		slog.Info("Sealed credentials stored before the cluster key.", "records", total)
	}
	return true, nil
}

// obtainClusterKey asks the other machines for the key, or creates it when this machine should.
func (m *Machine) obtainClusterKey(ctx context.Context) error {
	resp, err := m.cluster.ListMachines(ctx, nil)
	if err != nil {
		return fmt.Errorf("list machines: %w", err)
	}

	asked := 0
	var errs []error
	for _, mm := range resp.Machines {
		info := mm.Machine
		if info == nil || info.Id == m.state.ID || mm.State != pb.MachineMember_UP || info.Network == nil {
			continue
		}
		ip, err := info.Network.ManagementIp.ToAddr()
		if err != nil {
			continue
		}
		asked++
		k, err := fetchClusterKey(ctx, net.JoinHostPort(ip.String(), strconv.Itoa(constants.UnpackAPIPort)))
		if err == nil {
			if err = clusterkey.Save(m.config.DataDir, k); err != nil {
				return err
			}
			m.clusterKey.Set(k)
			slog.Info("Got the cluster key from another machine.", "machine", info.Name, "key_id", k.ID)
			return nil
		}
		if c := status.Code(err); c != codes.NotFound && c != codes.Unimplemented {
			errs = append(errs, fmt.Errorf("%s: %w", info.Name, err))
		}
	}

	// Only create a key when every other up machine answered that it has none, and no machine recorded holding one.
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	holders, err := m.sealing.Holders(ctx)
	if err != nil {
		return err
	}
	if len(holders) > 0 {
		return fmt.Errorf("machines that hold the cluster key aren't reachable (asked %d)", asked)
	}
	leader := ""
	for _, mm := range resp.Machines {
		if mm.Machine != nil && mm.State == pb.MachineMember_UP && (leader == "" || mm.Machine.Id < leader) {
			leader = mm.Machine.Id
		}
	}
	if leader != m.state.ID {
		return errors.New("no machine has the cluster key yet; the up machine with the lowest ID creates it")
	}
	return m.createClusterKey()
}

func fetchClusterKey(ctx context.Context, addr string) (clusterkey.Key, error) {
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(grpcversion.ClientUnaryInterceptor))
	if err != nil {
		return clusterkey.Key{}, err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, clusterKeyCallTimeout)
	defer cancel()
	resp, err := pb.NewMachineClient(conn).ClusterKey(ctx, &emptypb.Empty{})
	if err != nil {
		return clusterkey.Key{}, err
	}
	k := clusterkey.Key{ID: resp.Id, Bytes: resp.Key}
	if err = k.Validate(); err != nil {
		return clusterkey.Key{}, status.Error(codes.DataLoss, err.Error())
	}
	return k, nil
}

// sealingMembers lists every machine of the cluster for sealing.
func (m *Machine) sealingMembers(ctx context.Context) ([]sealing.Member, error) {
	resp, err := m.cluster.ListMachines(ctx, nil)
	if err != nil {
		return nil, err
	}
	out := make([]sealing.Member, 0, len(resp.Machines))
	for _, mm := range resp.Machines {
		if mm.Machine != nil {
			out = append(out, sealing.Member{ID: mm.Machine.Id, Name: mm.Machine.Name})
		}
	}
	return out, nil
}

// secretUsers lists the containers in the cluster for the secrets server.
func secretUsers(s *store.Store) func(ctx context.Context) ([]secrets.Container, error) {
	return func(ctx context.Context) ([]secrets.Container, error) {
		recs, err := s.ListContainers(ctx, store.ListOptions{})
		if err != nil {
			return nil, err
		}
		out := make([]secrets.Container, 0, len(recs))
		for _, r := range recs {
			c := r.Container
			out = append(out, secrets.Container{
				ServiceID: c.ServiceID(), ServiceName: c.ServiceName(), Spec: c.ServiceSpec.Container,
			})
		}
		return out, nil
	}
}
