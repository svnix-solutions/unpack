"""Checks the Metrics gRPC API through the cluster proxy on a real cluster.

  python3 test/metrics_api.py SOCKET MACHINES SERVICE
MACHINES is how many machines the cluster has, and SERVICE a service with a running container on each of them. Needs
grpcio and grpcio-tools. Prints PASS lines; exits non-zero on the first failure. Takes up to about 2 minutes, to wait
for a per-minute rollup.
"""
import math, os, sys, tempfile, time
import grpc
from grpc_tools import protoc

sock, machines, service = sys.argv[1], int(sys.argv[2]), sys.argv[3]
repo = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
gen = tempfile.mkdtemp()
inc = os.path.join(os.path.dirname(protoc.__file__), "_proto")
files = ["api/pb/metrics.proto", "api/pb/cluster.proto", "api/pb/machine.proto", "api/pb/common.proto",
         "google/rpc/status.proto"]
assert protoc.main(["", f"-I{repo}", f"-I{repo}/api/pb/vendor", f"-I{inc}", f"--python_out={gen}",
                    f"--grpc_python_out={gen}", *files]) == 0
sys.path.insert(0, gen)
from google.protobuf import empty_pb2, timestamp_pb2
from api.pb import metrics_pb2 as M, metrics_pb2_grpc as MG, cluster_pb2_grpc as CG

channel = grpc.insecure_channel(f"unix://{sock}")
stub = MG.MetricsStub(channel)
VERSION = [("uncloud-client-version", "0.22.0")]
names = [m.machine.name for m in CG.ClusterStub(channel).ListMachines(empty_pb2.Empty(), metadata=VERSION).machines]
assert len(names) == machines, names
ALL = VERSION + [("machines", n) for n in names]
E = M.MetricsEntity

def ok(msg): print("PASS ", msg, flush=True)

def ago(seconds):
    ts = timestamp_pb2.Timestamp()
    ts.FromSeconds(int(time.time() - seconds))
    return ts

def eventually(what, check, timeout):
    deadline = time.time() + timeout
    while True:
        try:
            return check()
        except AssertionError:
            if time.time() > deadline:
                print("FAIL ", what, flush=True)
                raise
            time.sleep(3)

def current():
    msgs = stub.Current(empty_pb2.Empty(), metadata=ALL, timeout=30).messages
    assert len(msgs) == machines, [m.metadata for m in msgs]
    return msgs

# 1. Every machine answers with a fresh sample of itself, its root filesystem and the service's container.
def first():
    for m in current():
        who = m.metadata.machine_name
        assert not m.metadata.error, (who, m.metadata.error)
        assert time.time() - m.time.seconds < 45, (who, m.time.seconds)
        assert m.containers_unavailable == "", (who, m.containers_unavailable)
        kinds = {}
        for e in m.entities:
            kinds.setdefault(e.entity.kind, []).append(e)
        [mach] = kinds[E.MACHINE]
        assert mach.values["cpu_count"] >= 1 and mach.values["mem_total"] > mach.values["mem_used"] > 0, mach.values
        root = [f for f in kinds[E.FILESYSTEM] if f.entity.name == "/"]
        assert root and 0 < root[0].values["fs_used"] < root[0].values["fs_total"], kinds[E.FILESYSTEM]
        svc = [c for c in kinds.get(E.CONTAINER, []) if c.entity.service_name == service]
        assert svc and svc[0].values["mem_used"] > 0 and svc[0].entity.service_id, (who, kinds.get(E.CONTAINER))
eventually("current metrics from every machine", first, 60)
ok(f"current metrics from all {machines} machines: machine, root filesystem and a {service} container")

# 2. Rates need two samples, so they show up once each machine has sampled twice.
def rates():
    for m in current():
        [mach] = [e for e in m.entities if e.entity.kind == E.MACHINE]
        assert "cpu_used" in mach.values and "net_rx" in mach.values and "wg_rx" in mach.values, mach.values
        assert 0 <= mach.values["cpu_used"] <= mach.values["cpu_count"], mach.values
eventually("rates on every machine", rates, 40)
ok("CPU and network rates on every machine")

# 3. The service's history across machines, by service ID.
svc_id = next(c.entity.service_id for m in current() for c in m.entities if c.entity.service_name == service)
def history():
    req = M.QueryMetricsRequest(start=ago(600), service_ids=[svc_id], metrics=["cpu_used", "mem_used"])
    msgs = stub.Query(req, metadata=ALL, timeout=30).messages
    series = [s for m in msgs for s in m.series]
    assert all(m.resolution == M.QueryMetricsRequest.SAMPLES for m in msgs), [m.resolution for m in msgs]
    assert len({s.entity.id for s in series}) >= machines, [s.entity.name for s in series]
    for s in series:
        assert [c.metric for c in s.columns] == ["cpu_used", "mem_used"], s.columns
        assert len(s.times) >= 2 and all(len(c.values) == len(s.times) and not c.max for c in s.columns), s
        assert s.times == sorted(s.times)
        assert all(v > 0 for v in s.columns[1].values), s.columns[1].values
eventually("service history", history, 40)
ok(f"{service} history from its containers on every machine, at sample resolution")

# 4. Per-minute rollups, with averages no bigger than maxima.
def minutes():
    req = M.QueryMetricsRequest(start=ago(3600), resolution=M.QueryMetricsRequest.MINUTES, entity_ids=["machine"],
                                metrics=["mem_used"])
    msgs = stub.Query(req, metadata=ALL, timeout=30).messages
    assert len(msgs) == machines
    for m in msgs:
        assert m.resolution == M.QueryMetricsRequest.MINUTES and len(m.series) == 1, m
        s = m.series[0]
        assert s.times and all(t % 60 == 0 for t in s.times), s.times
        avg, mx = s.columns[0].values[-1], s.columns[0].max[-1]
        assert not math.isnan(avg) and 0 < avg <= mx, (avg, mx)
eventually("per-minute rollups", minutes, 150)
ok("per-minute averages and maxima on every machine")

# 5. The retention is cluster-wide: set it through one machine, read it from every other, then restore it.
default = stub.GetRetention(empty_pb2.Empty(), metadata=VERSION, timeout=10)
try:
    stub.SetRetention(M.MetricsRetention(samples_seconds=60, minutes_seconds=86400), metadata=VERSION, timeout=10)
    raise AssertionError("a 1 minute sample retention was accepted")
except grpc.RpcError as e:
    assert e.code() == grpc.StatusCode.INVALID_ARGUMENT, e
want = M.MetricsRetention(samples_seconds=2 * 3600, minutes_seconds=14 * 86400)
assert stub.SetRetention(want, metadata=VERSION, timeout=10) == want
def replicated():
    for n in names:
        got = stub.GetRetention(empty_pb2.Empty(), metadata=VERSION + [("machine", n)], timeout=10)
        assert got == want, (n, got)
eventually("retention on every machine", replicated, 30)
stub.SetRetention(default, metadata=VERSION, timeout=10)
ok("retention: out-of-bounds refused, a change reaches every machine")
