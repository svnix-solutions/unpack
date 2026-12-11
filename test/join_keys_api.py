"""Checks the Join gRPC API through the cluster proxy on a real cluster.

Run on a machine without the join service, with the name of the machine that runs it:
  python3 test/join_keys_api.py SOCKET JOIN_MACHINE URL
Needs grpcio and grpcio-tools. Prints PASS lines; exits non-zero on the first failure.
"""
import os, sys, tempfile, time
import grpc
from grpc_tools import protoc

sock, join_machine, url = sys.argv[1:4]
repo = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
gen = tempfile.mkdtemp()
inc = os.path.join(os.path.dirname(protoc.__file__), "_proto")
files = ["api/pb/join.proto", "api/pb/common.proto", "google/rpc/status.proto"]
assert protoc.main(["", f"-I{repo}", f"-I{repo}/api/pb/vendor", f"-I{inc}", f"--python_out={gen}", f"--grpc_python_out={gen}", *files]) == 0
sys.path.insert(0, gen)
from google.protobuf import duration_pb2, empty_pb2
from api.pb import join_pb2 as J, join_pb2_grpc as JG

stub = JG.JoinStub(grpc.insecure_channel(f"unix://{sock}"))
VERSION = [("uncloud-client-version", "0.22.0")]

def ok(msg): print("PASS ", msg, flush=True)

# Every machine answers; only the one with the join service is enabled. Its keys include the two the e2e made.
resp = stub.ListJoinKeys(empty_pb2.Empty(), metadata=VERSION + [("machines", "*")])
by_name = {m.metadata.machine_name: m for m in resp.messages}
assert len(by_name) == 3 and all(not m.metadata.error for m in by_name.values()), resp
assert [n for n, m in by_name.items() if m.enabled] == [join_machine], resp
keys = by_name[join_machine].keys
named = [k for k in keys if k.name == "node-1"]
assert len(named) == 1 and named[0].uses == 1 and len(named[0].machine_ids) == 1, keys
ok("ListJoinKeys to all machines finds the join service and the machines that joined with its keys")

created = stub.CreateJoinKey(J.CreateJoinKeyRequest(url=url, uses=2, ttl=duration_pb2.Duration(seconds=600)),
                             metadata=VERSION + [("machine", join_machine)])
assert created.join_string.startswith(url + "#") and created.key.uses == 2, created
assert 590 < created.key.expires.seconds - time.time() <= 600, created.key.expires
ok("CreateJoinKey through the proxy returns a join string")

try:
    stub.CreateJoinKey(J.CreateJoinKeyRequest(url=url), metadata=VERSION)
    raise AssertionError("a machine without the join service created a key")
except grpc.RpcError as e:
    assert e.code() == grpc.StatusCode.FAILED_PRECONDITION, e
ok("CreateJoinKey on a machine without the join service fails with FailedPrecondition")

try:
    stub.CreateJoinKey(J.CreateJoinKeyRequest(url="not a url"), metadata=VERSION + [("machine", join_machine)])
    raise AssertionError("a bad URL was accepted")
except grpc.RpcError as e:
    assert e.code() == grpc.StatusCode.INVALID_ARGUMENT, e
ok("CreateJoinKey refuses a bad URL with InvalidArgument")

stub.RevokeJoinKey(J.RevokeJoinKeyRequest(id=created.key.id), metadata=VERSION + [("machine", join_machine)])
keys = stub.ListJoinKeys(empty_pb2.Empty(), metadata=VERSION + [("machine", join_machine)]).messages[0].keys
assert created.key.id not in [k.id for k in keys], keys
ok("RevokeJoinKey removes the key")
