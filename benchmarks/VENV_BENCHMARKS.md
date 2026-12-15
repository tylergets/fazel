# Python source indexing with rules_venv

2026-12-15 14:59 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds the same Python source index from the sources pinned in [flake.lock](../flake.lock).
Both tools run the upstream library rule and lint aspect. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_venv 0.40.0 | 3 | Cold | 0.213924 | 3.043293 | 14.23× |
| rules_venv 0.40.0 | 3 | Same checkout | 0.006251 | 2.421457 | 387.39× |
| rules_venv 0.40.0 | 3 | Fresh checkout, disk | 0.016177 | 2.527839 | 156.26× |
| rules_venv 0.40.0 | 3 | Fresh worker, HTTP | 0.018739 | 3.318082 | 177.06× |
| rules_venv 0.40.0 | 3 | Source edit | 0.010982 | 2.824975 | 257.23× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_venv 0.40.0 | Cold | 202.093 | 0.408 | 7.231 | 1676.097 | 475.416 |
| rules_venv 0.40.0 | Same checkout | 2.110 | 0.161 | 0.394 | 1246.763 | 381.364 |
| rules_venv 0.40.0 | Fresh checkout, disk | 11.619 | 0.442 | 0.445 | 1246.700 | 459.760 |
| rules_venv 0.40.0 | Fresh worker, HTTP | 13.362 | 0.436 | 1.247 | 1872.722 | 565.156 |
| rules_venv 0.40.0 | Source edit | 1.928 | 0.366 | 5.455 | 1309.946 | 526.149 |

## Targets

- rules_venv 0.40.0: `//python/mypy/index`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --venv 3`. Nix extracts the
  Python packages of rules_venv 0.40.0, including its original mypy_cache,
  mypy_paths and shared mypy_modules targets. The [consumer](../integration/venv)
  uses rules_python 2.5.2's PyInfo and rules_venv's target_sources_aspect.
- The products are a generated Python module, a lint and import index and
  checksums of the transitive sources. This measures analysis and indexing,
  not execution of mypy or installation of a Python environment.
- Both tools use eight jobs, offline dependencies and independent disk and
  loopback HTTP caches. Bazel 9.3.3 runs in batch mode with local execution
  and a pre-extracted installation. Bazel writes the index internally and
  caches the two shell actions. Fazel caches all three actions.
- Same checkout and the shared module edit reuse the cold checkout. Fresh
  checkout uses the warm disk cache. Fresh worker starts with an empty disk
  cache. Editing mypy_modules.py reruns only the checksum action. Tool order
  alternates. Workspace setup, cache seeding and product checks are untimed.
