"""End-to-end test of "unpackd join" against simulated daemons.

The simulated daemons use the real .proto files and the official gRPC
library, and copy unpackd's version, readiness, name and key checks.

  pip install grpcio grpcio-tools
  go build -o unpackd ./cmd/unpackd && python3 test/join_e2e.py ./unpackd join
"""
import base64, concurrent.futures as cf, ipaddress, json, os, secrets, socket, stat
import subprocess, sys, tempfile, threading, time, pathlib
import grpc
from grpc_tools import protoc

repo = pathlib.Path(__file__).resolve().parent.parent
binary = [os.path.abspath(sys.argv[1]), *sys.argv[2:]]
tmp = pathlib.Path(tempfile.mkdtemp(prefix="ucj"))
gen = tmp / "gen"; gen.mkdir()
inc = os.path.join(os.path.dirname(protoc.__file__), "_proto")
files = ["api/pb/common.proto", "api/pb/machine.proto", "api/pb/cluster.proto", "google/rpc/status.proto"]
assert protoc.main(["", f"-I{repo}", f"-I{repo}/api/pb/vendor", f"-I{inc}", f"--python_out={gen}", f"--grpc_python_out={gen}", *files]) == 0
sys.path.insert(0, str(gen))
from google.protobuf import empty_pb2
from api.pb import cluster_pb2 as C, cluster_pb2_grpc as CG, machine_pb2 as M, machine_pb2_grpc as MG

ip = lambda s: ipaddress.ip_address(s).packed


class Version(grpc.ServerInterceptor):
    def intercept_service(self, cont, details):
        md = dict(details.invocation_metadata)
        if md.get("uncloud-client-version", "0") < "0.20.0":
            def deny(_, ctx): ctx.abort(grpc.StatusCode.FAILED_PRECONDITION, "version check failed")
            return grpc.unary_unary_rpc_method_handler(deny)
        return cont(details)


class Node(MG.MachineServicer, CG.ClusterServicer):
    def __init__(self, name, member=False):
        self.name, self.pub, self.joined, self.fail_join = name, secrets.token_bytes(32), None, 0
        self.machines, self.adding, self.overlap = [], 0, False
        self.info = M.MachineInfo(hostname=name)
        self.sock = str(tmp / f"{name}-{secrets.token_hex(3)}.sock")
        if member:
            self.info.id, self.info.name = secrets.token_hex(16), name
            self.info.network.public_key = self.pub
            self.machines.append(self.info)
        self.srv = grpc.server(cf.ThreadPoolExecutor(16), interceptors=[Version()])
        MG.add_MachineServicer_to_server(self, self.srv); CG.add_ClusterServicer_to_server(self, self.srv)
        self.srv.add_insecure_port("unix:" + self.sock); self.srv.start()

    def InspectMachine(self, r, c):
        return M.InspectMachineResponse(machines=[M.MachineDetails(machine=self.info, store_version={"actor-a": 41, "actor-b": 2**40})])
    def CheckPrerequisites(self, r, c): return M.CheckPrerequisitesResponse(satisfied=True)
    def Token(self, r, c):
        t = {"PublicKey": self.pub.hex(), "PublicIP": "203.0.113.9", "Endpoints": ["192.168.1.11:51820", "[2001:db8::1]:51820"]}
        return M.TokenResponse(token="mtkn:" + base64.b64encode(json.dumps(t).encode()).decode())
    def JoinCluster(self, r, c):
        if self.fail_join:
            self.fail_join -= 1; c.abort(grpc.StatusCode.INTERNAL, "simulated crash: 100% ✓")
        if r.machine.network.public_key != self.pub: c.abort(grpc.StatusCode.INVALID_ARGUMENT, "key mismatch")
        self.joined = r; self.info.id = r.machine.id; self.info.name = r.machine.name
        return empty_pb2.Empty()
    def ListMachines(self, r, c):
        if not self.info.id: c.abort(grpc.StatusCode.UNAVAILABLE, "not ready")
        return C.ListMachinesResponse(machines=[C.MachineMember(machine=m, state=1) for m in self.machines])
    def AddMachine(self, r, c):
        # Like unpackd: pick a subnet with no lock, so overlapping calls would clash.
        self.adding += 1; self.overlap |= self.adding > 1
        n = len(self.machines); time.sleep(0.05)
        if any(m.name == r.name for m in self.machines):
            self.adding -= 1; c.abort(grpc.StatusCode.ALREADY_EXISTS, f'machine with name "{r.name}" already exists')
        m = M.MachineInfo(id=secrets.token_hex(16), name=r.name, network=r.network)
        if r.HasField("public_ip"): m.public_ip.CopyFrom(r.public_ip)
        m.network.subnet.ip.ip = ip(f"10.210.{n}.0"); m.network.subnet.bits = 24
        self.machines.append(m); self.adding -= 1
        return C.AddMachineResponse(machine=m)


def run(*a): return subprocess.run([*binary, *a], capture_output=True, text=True, timeout=60)
data = tmp / "data"; data.mkdir(mode=0o700)
with socket.socket() as s: s.bind(("127.0.0.1", 0)); port = s.getsockname()[1]
url = f"https://127.0.0.1:{port}"
def key(*a):
    r = run("key", "create", "--data", str(data), "--url", url, *a); assert r.returncode == 0, r.stderr
    return r.stdout.strip()
def agent(node, join, *a, wait=True, timeout=20):
    f = tmp / f"join-{secrets.token_hex(4)}"; f.write_text(join + "\n")
    p = subprocess.Popen([*binary, "agent", "--join-file", str(f), "--socket", node.sock, "--retry", "300ms", *a], stderr=subprocess.PIPE, text=True)
    if not wait: return p, f
    try: _, err = p.communicate(timeout=timeout)
    except subprocess.TimeoutExpired: p.kill(); _, err = p.communicate(); return None, err, f
    return p.returncode, err, f
def ok(name): print("PASS", name)

edge = Node("edge-1", member=True)
svc = subprocess.Popen([*binary, "serve", "--data", str(data), "--socket", edge.sock, "--listen", f"127.0.0.1:{port}"], stderr=open(tmp / "svc.log", "w"))
try:
    for _ in range(50):
        try: socket.create_connection(("127.0.0.1", port), 1).close(); break
        except OSError: time.sleep(0.1)

    k1 = key("--name", "ggn-1"); n1 = Node("localhost")
    rc, err, f = agent(n1, k1); assert rc == 0, err
    j = n1.joined
    assert j.machine.name == "ggn-1" and [m.name for m in j.other_machines] == ["edge-1"]
    assert dict(j.min_store_version) == {"actor-a": 41, "actor-b": 2**40}
    assert [(e.ip.ip, e.port) for e in j.machine.network.endpoints] == [(ip("192.168.1.11"), 51820), (ip("2001:db8::1"), 51820)]
    assert not j.machine.HasField("public_ip") and not f.exists()
    ok("node joins, gets peers and store version, and deletes its join file")

    rc, err, f = agent(n1, k1); assert rc == 0 and "Already a cluster member" in err and not f.exists()
    ok("agent on an existing member does nothing")

    # A key only a new one can replace ends the agent, with the reason and what to do.
    n = Node("thief"); rc, err, f = agent(n, k1, timeout=5); assert rc == 1 and "already used" in err and not n.joined
    assert "put a new join string in" in err and err.count("join service:") == 1 and f.exists()
    ok("used key is refused for a second node, and the agent stops")

    n = Node("x"); rc, err, _ = agent(n, k1[:-4] + "AAAA", timeout=5); assert rc == 1 and "unknown join key" in err and not n.joined
    ok("wrong key is refused")

    ke = key("--ttl", "1s"); time.sleep(1.2)
    rc, err, _ = agent(n, ke, timeout=5); assert rc == 1 and "expired" in err
    ok("expired key is refused")

    base, frag = k1.split("#"); rc, err, _ = agent(n, f"{base}#{'A'*43}.{frag.split('.')[1]}", timeout=2)
    assert rc is None and "certificate doesn't match" in err
    ok("fake join service is rejected, and the agent keeps trying")

    n = Node("retry"); n.fail_join = 2; before = len(edge.machines)
    rc, err, _ = agent(n, key()); assert rc == 0 and "100% ✓" in err and len(edge.machines) == before + 1
    ok("node that fails halfway retries without registering twice")

    edge.machines = [m for m in edge.machines if m.name != "retry"]; n.info.id = ""; n.joined = None
    kr = key("--name", "gone"); g = Node("gone"); assert agent(g, kr)[0] == 0
    edge.machines = [m for m in edge.machines if m.name != "gone"]; g.info.id = ""; g.joined = None
    rc, err, _ = agent(g, kr, timeout=5); assert rc == 1 and "was removed" in err and not g.joined
    ok("removed node can't come back with its old key")

    rc, err, _ = agent(Node("y"), key("--name", "ggn-1"), timeout=2); assert rc is None and "already exists" in err
    assert "refused the node, will retry" in err
    ok("duplicate machine name is refused, and the agent retries in case it's freed")

    n = Node("vps-2"); rc, err, _ = agent(n, key(), "--public-ip", "auto", "--wg-port", "51999"); assert rc == 0, err
    assert n.joined.machine.public_ip.ip == ip("203.0.113.9") and n.joined.wireguard_port == 51999
    assert {e.port for e in n.joined.machine.network.endpoints} == {51999}
    ok("public IP and custom WireGuard port")

    kb = key("--uses", "20"); nodes = [Node("localhost") for _ in range(20)]
    ps = [agent(n, kb, wait=False)[0] for n in nodes]
    for p in ps: _, e = p.communicate(timeout=60); assert p.returncode == 0, e
    subs = [n.joined.machine.network.subnet.ip.ip for n in nodes]
    assert len(set(subs)) == 20 and not edge.overlap and len({n.joined.machine.name for n in nodes}) == 20
    ok("20 nodes at once get 20 different subnets and names")

    raw = (data / "keys.json").read_text(); assert k1.split(".")[-1] not in raw
    assert all(stat.S_IMODE((data / x).stat().st_mode) == 0o600 for x in ("keys.json", "tls.pem"))
    kid = [l.split()[0] for l in run("key", "list", "--data", str(data)).stdout.splitlines()[1:]][-1]
    kz = key("--name", "zz"); kid = run("key", "list", "--data", str(data)).stdout.splitlines()[-1].split()[0]
    assert run("key", "revoke", "--data", str(data), kid).returncode == 0
    z = Node("zz"); rc, err, _ = agent(z, kz, timeout=5); assert rc == 1 and "unknown join key" in err
    ok("keys are stored hashed, files are private, revoke works")
finally:
    svc.terminate()
