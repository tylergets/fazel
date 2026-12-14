"""Paired cold builds: same binary and actions, different execution trees."""

import argparse
import hashlib
import json
from pathlib import Path
import shutil
import statistics
import subprocess
import sys
import tempfile
import time


def artifacts(root):
    digest = hashlib.sha256()
    count = 0
    for path in sorted(root.rglob("*")):
        if path.is_dir():
            continue
        if path.is_symlink() or not path.is_file():
            raise ValueError(path)
        digest.update(str(path.relative_to(root)).encode() + b"\0")
        digest.update(bytes([path.stat().st_mode & 0o111]))
        digest.update(hashlib.sha256(path.read_bytes()).digest())
        count += 1
    return count, digest.hexdigest()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--departments", type=int, default=1000)
    parser.add_argument("--rounds", type=int, default=3)
    args = parser.parse_args()
    if min(args.rounds, args.departments) < 1:
        parser.error("counts must be positive")
    project = Path(__file__).resolve().parents[1]
    samples = {"isolated": [], "local": []}
    expected = None
    with tempfile.TemporaryDirectory() as tmp:
        exe = Path(tmp, "fazel")
        subprocess.run(["go", "build", "-o", exe, "./cmd/fazel"], cwd=project, check=True)
        src = Path(tmp, "src")
        subprocess.run([sys.executable, project / "scripts/generate_catalog.py", src,
                        "--departments", str(args.departments)], check=True)
        for i in range(args.rounds):
            for strategy in (samples if i % 2 == 0 else reversed(samples)):
                with tempfile.TemporaryDirectory(dir=tmp) as run:
                    workspace = shutil.copytree(src, Path(run, "workspace"))
                    cmd = [exe, "build", "--stats", "--cache-dir", Path(run, "cache"),
                           "--spawn_strategy", strategy, "--cleanup=immediate", "//catalog:build"]
                    start = time.perf_counter()
                    output = subprocess.check_output(cmd, cwd=workspace)
                    elapsed = time.perf_counter() - start
                    stats = json.loads(output)
                    files = artifacts(workspace / "fazel-bin")
                    if stats["analysis_hit"] or stats["action_hits"] or not (
                        stats["executed_actions"] == files[0] == args.departments * 100 + 1
                    ):
                        raise RuntimeError((files, stats))
                    if expected is not None and expected != files:
                        raise RuntimeError(f"artifact mismatch: {expected} vs {files}")
                    expected = files
                    samples[strategy].append(elapsed)
                    print(f"{i + 1} {strategy}: {elapsed:.3f}s {files} {stats}", flush=True)
    delta = [a - b for a, b in zip(samples["isolated"], samples["local"])]
    print(f"Median paired saving: {statistics.median(delta):.3f}s")


if __name__ == "__main__":
    main()
