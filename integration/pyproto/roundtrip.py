import sys
from pathlib import Path

sys.path[:0] = sys.argv[2:]
from ortools.math_opt.rpc_pb2 import SolveRequest

request = SolveRequest()
request.model.name = "roundtrip"
wire = request.SerializeToString()
assert SolveRequest.FromString(wire).model.name == "roundtrip"
Path(sys.argv[1]).write_bytes(wire)
