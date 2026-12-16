# Java test resources with rules_java and Bazel 7

2026-12-16 14:21 UTC. Median seconds over 3 runs per tool and cache state. Each CLI invocation
builds Bazel's Starlark annotation processor test from the sources pinned in [flake.lock](../flake.lock).
Both tools use the upstream BUILD files and macros. The harness checks file type, relative path, SHA-256,
executable bits and any symlink targets after every build.

| Package | Products | Cache | Fazel (s) | Bazel (s) | Bazel / Fazel |
| --- | ---: | --- | ---: | ---: | ---: |
| StarlarkMethodProcessorTest | 115 | Cold | 12.094 | 20.867 | 1.73× |
| StarlarkMethodProcessorTest | 115 | Same checkout | 0.112 | 4.429 | 39.45× |
| StarlarkMethodProcessorTest | 115 | Fresh checkout, disk | 0.155 | 5.920 | 38.28× |
| StarlarkMethodProcessorTest | 115 | Fresh worker, HTTP | 0.336 | 8.683 | 25.85× |
| StarlarkMethodProcessorTest | 115 | Source edit | 0.026 | 4.930 | 192.47× |

## Stage medians (ms)

Fazel reports analysis (including repositories), source inputs and execution
(including cache restore and publication). Bazel's profile groups loading,
analysis and execution together. Its first interval starts at command
initialization and ends when combined analysis and execution begin.
Separate medians exclude some process overhead and need not sum to wall time.

| Package | Cache | Fazel analysis | Inputs | Execution | Bazel init + patterns | Bazel load + build |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| StarlarkMethodProcessorTest | Cold | 42.454 | 8.969 | 12042.423 | 1539.562 | 18465.095 |
| StarlarkMethodProcessorTest | Same checkout | 3.970 | 4.547 | 96.442 | 1661.520 | 1774.633 |
| StarlarkMethodProcessorTest | Fresh checkout, disk | 5.188 | 10.329 | 131.029 | 1611.960 | 3422.280 |
| StarlarkMethodProcessorTest | Fresh worker, HTTP | 13.891 | 10.884 | 300.710 | 2293.072 | 5045.260 |
| StarlarkMethodProcessorTest | Source edit | 3.746 | 5.378 | 11.876 | 1592.258 | 2033.128 |

## Targets

- StarlarkMethodProcessorTest: `//src/test/java/net/starlark/java/annot/processor:StarlarkMethodProcessorTest`

## Scope and method

- Reproduce with `./scripts/benchmark.sh --java-resources 3`.
  Both tools build the original StarlarkMethodProcessorTest target from
  Bazel 7.6.0 with rules_java 7.11.1, Java Tools 13.8 and OpenJDK 21.
- Eight jobs, alternating tool order, Bazel batch mode. Cold builds start
  with empty action caches. The edit reuses the original checkout. Fresh
  workers use empty local caches and independently seeded loopback HTTP caches.
- This run shared the host with integration tests.
- The 115 products include the exec-configured ijar and singlejar tools,
  their C++ objects, the compiled class JAR and the test JAR containing
  31 Java source resources. Test execution is outside the timer.
- A comment edit in GoldenCase.java changes only the resource JAR.
  Fazel runs singlejar and restores the other 79 actions.
