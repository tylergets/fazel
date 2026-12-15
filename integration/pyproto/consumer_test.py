from pathlib import Path

from ortools.math_opt.rpc_pb2 import SolveRequest

wire = Path(__file__).with_name("request.pb").read_bytes()
assert SolveRequest.FromString(wire).model.name == "roundtrip"
print("MathOpt request verified")
