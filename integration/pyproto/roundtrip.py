import sys
from pathlib import Path

sys.path[:0] = sys.argv[2:]
from ortools.math_opt.rpc_pb2 import SolveRequest

request = SolveRequest()
model_name = "roundtrip"
request.model.name = model_name
wire = request.SerializeToString()
assert SolveRequest.FromString(wire).model.name == model_name
Path(sys.argv[1]).write_bytes(wire)
