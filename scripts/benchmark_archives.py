"""Measure cold registry analysis without running compiler actions."""

import argparse
import json
import os
from pathlib import Path
import shutil
import statistics
import subprocess
import tempfile

from benchmark_staging import artifacts


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binaries", type=Path, nargs="+")
    parser.add_argument("--rounds", type=int, default=8)
    args = parser.parse_args()
    if args.rounds < 1:
        parser.error("rounds must be positive")
    samples = {exe.resolve(): [] for exe in args.binaries}
    expected = None
    for i in range(args.rounds):
        for exe in reversed(samples) if i % 2 else samples:
            with tempfile.TemporaryDirectory() as tmp:
                src = shutil.copytree(os.environ["MODULE_RE2_SRC"], Path(tmp, "src"))
                cache = Path(tmp, "cache")
                cmd = [exe, "build", "--stats", "--cache-dir", cache,
                       "@com_google_absl//absl/base:config", "@com_google_googletest//:LICENSE"]
                stats = json.loads(subprocess.check_output(cmd, cwd=src))
                files = artifacts(cache / "repositories")
                if stats["analysis_hit"] or stats["executed_actions"] or stats["action_hits"]:
                    raise RuntimeError(stats)
                if not files[0] or (expected is not None and expected != files):
                    raise RuntimeError(f"repository mismatch: {expected} vs {files}")
                expected = files
                samples[exe].append(stats["analysis_us"] / 1000)
    print("Extracted files and fingerprint:", expected)
    for exe, times in samples.items():
        print(f"{exe}: median {statistics.median(times):.3f} ms over {len(times)} runs")


if __name__ == "__main__":
    main()
