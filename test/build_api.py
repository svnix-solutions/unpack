"""Checks the Build gRPC API through the cluster proxy on a real cluster.

The repository is served over ssh by a git-shell user on another machine, with a deploy key:
  python3 test/build_api.py SOCKET BUILD_MACHINE PUSH_MACHINE REPO_URL KEY OTHER_KEY HEAD_COMMIT V1_COMMIT
KEY is authorised for the repository, OTHER_KEY isn't. Needs grpcio and grpcio-tools. Prints PASS lines; exits
non-zero on the first failure. Also checks FetchFiles, which reads files from the same repository.
"""
import os, sys, tempfile
import grpc
from grpc_tools import protoc

sock, build_machine, push_machine, url, key_file, other_key_file, head, v1 = sys.argv[1:9]
repo = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
gen = tempfile.mkdtemp()
inc = os.path.join(os.path.dirname(protoc.__file__), "_proto")
files = ["api/pb/build.proto", "api/pb/cluster.proto", "api/pb/machine.proto", "api/pb/common.proto",
         "google/rpc/status.proto"]
assert protoc.main(["", f"-I{repo}", f"-I{repo}/api/pb/vendor", f"-I{inc}", f"--python_out={gen}",
                    f"--grpc_python_out={gen}", *files]) == 0
sys.path.insert(0, gen)
from google.protobuf import empty_pb2
from api.pb import build_pb2 as B, build_pb2_grpc as BG, cluster_pb2_grpc as CG

channel = grpc.insecure_channel(f"unix://{sock}")
stub = BG.BuildStub(channel)
VERSION = [("uncloud-client-version", "0.22.0")]
ON_BUILDER = VERSION + [("machine", build_machine)]
key, other_key = open(key_file).read(), open(other_key_file).read()

def ok(msg): print("PASS ", msg, flush=True)

def build(req):
    """Runs a build and returns (phases, logs, result)."""
    phases, logs, result = [], [], None
    for ev in stub.BuildImage(req, metadata=ON_BUILDER, timeout=600):
        kind = ev.WhichOneof("event")
        if kind == "phase":
            phases.append((B.BuildPhase.Phase.Name(ev.phase.phase), ev.phase.machine_id))
        elif kind == "log":
            logs.append(ev.log)
        else:
            result = ev.result
    return phases, logs, result

def expect_error(req, code, text):
    try:
        build(req)
    except grpc.RpcError as e:
        assert e.code() == code and text in e.details(), (e.code(), e.details())
        return
    raise AssertionError(f"build succeeded, expected {code}")

machines = CG.ClusterStub(channel).ListMachines(empty_pb2.Empty(), metadata=VERSION).machines
ids = {m.machine.name: m.machine.id for m in machines}
push_id = ids[push_machine]

def ssh_auth(private_key, known_hosts=""):
    return B.GitAuth(ssh=B.GitSSHAuth(private_key=private_key, known_hosts=known_hosts))

phases, logs, result = build(B.BuildImageRequest(
    repo_url=url, auth=ssh_auth(key), image="e2e/app", extra_tag="latest", push_machine_ids=[push_id]))
assert result.commit == head, result
assert list(result.tags) == [f"e2e/app:{head[:12]}", "e2e/app:latest"], result.tags
assert list(result.pushed_machine_ids) == [push_id], result
assert result.image_id.startswith("sha256:"), result
assert result.host_key.split()[1].startswith("ssh-") or result.host_key.split()[1].startswith("ecdsa-"), result
assert phases == [("CLONING", ""), ("BUILDING", ""), ("PUSHING", push_id)], phases
out = "\n".join(logs)
assert "Checked out main at " + head in out and " DONE " in out and f"to {push_machine}" in out, out
ok("BuildImage clones over ssh with a deploy key, builds with BuildKit and pushes to another machine")

phases, logs, result = build(B.BuildImageRequest(
    repo_url=url, auth=ssh_auth(key, result.host_key), ref="v1", image="e2e/app"))
assert result.commit == v1 and list(result.tags) == [f"e2e/app:{v1[:12]}"], result
assert any("COPY msg.txt /msg.txt" in l for l in logs) and not result.pushed_machine_ids, (logs, result)
ok("BuildImage builds a tag with the pinned host key, and keeps the image on the building machine")

# Any valid key that isn't the server's will do: the other deploy key's public half.
wrong_host = result.host_key.split()[0] + " " + " ".join(open(other_key_file + ".pub").read().split()[:2])
expect_error(B.BuildImageRequest(repo_url=url, auth=ssh_auth(key, wrong_host), image="e2e/app"),
             grpc.StatusCode.FAILED_PRECONDITION, "doesn't match the trusted key")
ok("BuildImage refuses a server whose host key doesn't match the pinned one")

expect_error(B.BuildImageRequest(repo_url=url, auth=ssh_auth(other_key), image="e2e/app"),
             grpc.StatusCode.FAILED_PRECONDITION, "clone")
ok("BuildImage fails to clone with a key the repository doesn't accept")

expect_error(B.BuildImageRequest(repo_url="http://example.com/app.git", image="e2e/app"),
             grpc.StatusCode.INVALID_ARGUMENT, "only https:// and ssh://")
ok("BuildImage refuses plain http repositories")

host_key = result.host_key
fetched = stub.FetchFiles(B.FetchFilesRequest(
    repo_url=url, auth=ssh_auth(key, host_key), ref="v1", paths=["msg.txt", "./Dockerfile"]),
    metadata=ON_BUILDER, timeout=120)
assert fetched.commit == v1, fetched.commit
assert [f.path for f in fetched.files] == ["msg.txt", "Dockerfile"], fetched.files
assert fetched.files[0].content == b"built by unpack v1\n" and b"FROM busybox" in fetched.files[1].content, fetched
ok("FetchFiles reads files at a tag over ssh with the pinned host key")

try:
    stub.FetchFiles(B.FetchFilesRequest(repo_url=url, auth=ssh_auth(key, host_key), paths=["missing.yaml"]),
                    metadata=ON_BUILDER, timeout=120)
    raise AssertionError("fetched a missing file")
except grpc.RpcError as e:
    assert e.code() == grpc.StatusCode.NOT_FOUND and "missing.yaml" in e.details(), (e.code(), e.details())
ok("FetchFiles names a file the commit doesn't have")

try:
    stub.FetchFiles(B.FetchFilesRequest(repo_url=url, auth=ssh_auth(key, host_key), ref="nope", paths=["msg.txt"]),
                    metadata=ON_BUILDER, timeout=120)
    raise AssertionError("fetched a missing ref")
except grpc.RpcError as e:
    assert e.code() == grpc.StatusCode.FAILED_PRECONDITION and 'no branch or tag named "nope"' in e.details(), \
        (e.code(), e.details())
ok("FetchFiles refuses a ref the repository doesn't have")
