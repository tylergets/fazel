# Upstream Bazel target benchmarks

2026-12-14 16:38 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
uses a fresh workspace from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| OR-Tools 9.11 protobuf | 292 | Cold | 8.450 | 12.794 | 1.51× |
| OR-Tools 9.11 protobuf | 292 | Warm disk | 0.049 | 3.522 | 72.37× |
| OR-Tools 9.11 protobuf | 292 | GLPK schema edit | 1.833 | 5.377 | 2.93× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| OR-Tools 9.11 protobuf | Cold | 90.484 | 2.480 | 8352.147 | 1196.604 | 10732.387 |
| OR-Tools 9.11 protobuf | Warm disk | 16.696 | 3.264 | 22.441 | 1196.691 | 1536.915 |
| OR-Tools 9.11 protobuf | GLPK schema edit | 17.226 | 3.393 | 1808.240 | 1206.493 | 3382.076 |

## Targets

- OR-Tools 9.11 protobuf: `//:roundtrip`, `//ortools/algorithms:set_cover_proto`, `//ortools/algorithms:set_cover_cc_proto`, `//ortools/bop:bop_parameters_proto`, `//ortools/bop:bop_parameters_cc_proto`, `//ortools/constraint_solver:assignment_proto`, `//ortools/constraint_solver:assignment_cc_proto`, `//ortools/constraint_solver:search_limit_proto`, `//ortools/constraint_solver:search_limit_cc_proto`, `//ortools/constraint_solver:demon_profiler_proto`, `//ortools/constraint_solver:demon_profiler_cc_proto`, `//ortools/constraint_solver:routing_ils_proto`, `//ortools/constraint_solver:routing_ils_cc_proto`, `//ortools/constraint_solver:search_stats_proto`, `//ortools/constraint_solver:search_stats_cc_proto`, `//ortools/constraint_solver:solver_parameters_proto`, `//ortools/constraint_solver:solver_parameters_cc_proto`, `//ortools/constraint_solver:routing_enums_proto`, `//ortools/constraint_solver:routing_enums_cc_proto`, `//ortools/constraint_solver:routing_parameters_proto`, `//ortools/constraint_solver:routing_parameters_cc_proto`, `//ortools/glop:parameters_proto`, `//ortools/glop:parameters_cc_proto`, `//ortools/graph:flow_problem_proto`, `//ortools/graph:flow_problem_cc_proto`, `//ortools/gscip:gscip_proto`, `//ortools/gscip:gscip_cc_proto`, `//ortools/linear_solver:linear_solver_proto`, `//ortools/linear_solver:linear_solver_cc_proto`, `//ortools/math_opt:callback_proto`, `//ortools/math_opt:callback_cc_proto`, `//ortools/math_opt:model_proto`, `//ortools/math_opt:model_cc_proto`, `//ortools/math_opt:model_parameters_proto`, `//ortools/math_opt:model_parameters_cc_proto`, `//ortools/math_opt:model_update_proto`, `//ortools/math_opt:model_update_cc_proto`, `//ortools/math_opt:parameters_proto`, `//ortools/math_opt:parameters_cc_proto`, `//ortools/math_opt:result_proto`, `//ortools/math_opt:result_cc_proto`, `//ortools/math_opt:solution_proto`, `//ortools/math_opt:solution_cc_proto`, `//ortools/math_opt:sparse_containers_proto`, `//ortools/math_opt:sparse_containers_cc_proto`, `//ortools/math_opt:infeasible_subsystem_proto`, `//ortools/math_opt:infeasible_subsystem_cc_proto`, `//ortools/math_opt:rpc_proto`, `//ortools/math_opt:rpc_cc_proto`, `//ortools/math_opt/solvers:osqp_proto`, `//ortools/math_opt/solvers:osqp_cc_proto`, `//ortools/math_opt/solvers:glpk_proto`, `//ortools/math_opt/solvers:glpk_cc_proto`, `//ortools/math_opt/solvers:gurobi_proto`, `//ortools/math_opt/solvers:gurobi_cc_proto`, `//ortools/math_opt/solvers:highs_proto`, `//ortools/math_opt/solvers:highs_cc_proto`, `//ortools/packing:vector_bin_packing_proto`, `//ortools/packing:vector_bin_packing_cc_proto`, `//ortools/packing:multiple_dimensions_bin_packing_proto`, `//ortools/packing:multiple_dimensions_bin_packing_cc_proto`, `//ortools/pdlp:solve_log_proto`, `//ortools/pdlp:solve_log_cc_proto`, `//ortools/pdlp:solvers_proto`, `//ortools/pdlp:solvers_cc_proto`, `//ortools/routing/parsers:capacity_planning_proto`, `//ortools/routing/parsers:capacity_planning_cc_proto`, `//ortools/sat:sat_parameters_proto`, `//ortools/sat:sat_parameters_cc_proto`, `//ortools/sat:cp_model_proto`, `//ortools/sat:cp_model_cc_proto`, `//ortools/sat:boolean_problem_proto`, `//ortools/sat:boolean_problem_cc_proto`, `//ortools/scheduling:jobshop_scheduling_proto`, `//ortools/scheduling:jobshop_scheduling_cc_proto`, `//ortools/scheduling:rcpsp_proto`, `//ortools/scheduling:rcpsp_cc_proto`, `//ortools/scheduling:course_scheduling_proto`, `//ortools/scheduling:course_scheduling_cc_proto`, `//ortools/service/v1:optimization_proto`, `//ortools/service/v1:optimization_cc_proto`, `//ortools/service/v1/mathopt:model_proto`, `//ortools/service/v1/mathopt:model_cc_proto`, `//ortools/service/v1/mathopt:solution_proto`, `//ortools/service/v1/mathopt:solution_cc_proto`, `//ortools/service/v1/mathopt:result_proto`, `//ortools/service/v1/mathopt:result_cc_proto`, `//ortools/service/v1/mathopt:model_parameters_proto`, `//ortools/service/v1/mathopt:model_parameters_cc_proto`, `//ortools/service/v1/mathopt:sparse_containers_proto`, `//ortools/service/v1/mathopt:sparse_containers_cc_proto`, `//ortools/service/v1/mathopt:parameters_proto`, `//ortools/service/v1/mathopt:parameters_cc_proto`, `//ortools/util:optional_boolean_proto`, `//ortools/util:optional_boolean_cc_proto`, `//ortools/util:int128_proto`, `//ortools/util:int128_cc_proto`

## Scope and method

- Build all 48 proto_library targets and all 48 cc_proto_library wrappers
  in 17 Google OR-Tools 9.11 packages. Nix copies the original schemas and
  BUILD files, supplies a root module and adds a C++ MathOpt round-trip
  consumer. The solver implementations are outside this workload.
- Both tools use rules_proto 5.3.0-21.7, rules_cc 0.0.9 and the Nix build
  of protobuf 21.12 (protoc, well-known types, headers and runtime).
- Compare 50 descriptor sets, 48 generated C++ pairs, 49 objects, 48 static
  and 48 shared libraries and the linked executable. A warm build restores
  all 244 Fazel actions. Adding a field to GlpkParametersProto reruns 13
  actions and restores 231. Compare every product against the edited build.
- Both tools use the pinned Nix environment. Bazel 7.6.0 uses batch mode,
  local execution, static dependency linking (--dynamic_mode=off) and a new
  output base. Bazel itself is pre-extracted. Rule archives are available offline.
- Each round uses new disk caches for cold builds. Warm builds reuse only
  the respective tool's disk cache. Tool order alternates across rounds.
  Timing includes analysis, compilation, linking and writing outputs, but
  excludes source copying, artifact checks and running the test binaries.
