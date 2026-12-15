# Ruff linting with rules_venv

2026-12-15 15:25 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
checks the same Python library from the sources pinned in [flake.lock](../flake.lock).
Both tools run the upstream Python library rule and Ruff aspect. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| rules_venv + Ruff 0.17.6 | 4 | Cold | 0.663346 | 5.658754 | 8.53× |
| rules_venv + Ruff 0.17.6 | 4 | Same checkout | 0.007464 | 3.903806 | 522.99× |
| rules_venv + Ruff 0.17.6 | 4 | Fresh checkout, disk | 0.013252 | 4.324753 | 326.34× |
| rules_venv + Ruff 0.17.6 | 4 | Fresh worker, HTTP | 0.223086 | 5.588404 | 25.05× |
| rules_venv + Ruff 0.17.6 | 4 | Source edit | 0.243756 | 4.381306 | 17.97× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| rules_venv + Ruff 0.17.6 | Cold | 391.680 | 16.838 | 250.524 | 1895.124 | 2512.655 |
| rules_venv + Ruff 0.17.6 | Same checkout | 3.555 | 0.224 | 0.210 | 1648.979 | 1272.918 |
| rules_venv + Ruff 0.17.6 | Fresh checkout, disk | 5.632 | 1.851 | 0.447 | 1676.105 | 1634.280 |
| rules_venv + Ruff 0.17.6 | Fresh worker, HTTP | 199.927 | 16.545 | 1.542 | 1952.467 | 2507.262 |
| rules_venv + Ruff 0.17.6 | Source edit | 3.253 | 0.235 | 234.030 | 1564.186 | 1826.216 |

## Targets

- rules_venv + Ruff 0.17.6: `//:lint`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --ruff 3`. The [fixture](../integration/venv_ruff)
  registers the upstream Ruff toolchain and a Nix Python runtime. Both
  tools run rules_venv 0.40.0's py_ruff_aspect, target_sources_aspect,
  virtual environment wrapper and Ruff runner with the pinned Linux binary.
- The four products are the launcher, venv configuration, runfiles manifest
  and success marker. Bazel writes three internally and caches the lint
  action. Fazel caches all four. The edit adds a type annotation and reruns
  just Ruff. The marker stays empty on success. TestVenvRuff separately
  checks that an undefined name fails both builds with F821.
- Both tools use eight jobs, offline dependencies and independent disk and
  loopback HTTP caches. Bazel 9.3.3 runs in batch mode with local execution
  and a pre-extracted installation. Same checkout and source edit reuse
  the cold checkout. Fresh checkout uses the warm disk cache. Fresh worker
  starts with an empty disk cache. Tool order alternates. Workspace setup,
  cache seeding and product checks are untimed.
