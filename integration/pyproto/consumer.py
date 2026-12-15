import sys

from ortools.math_opt.rpc_pb2 import SolveRequest

request = SolveRequest()
request.model.name = sys.argv[1]
print(SolveRequest.FromString(request.SerializeToString()).model.name)
