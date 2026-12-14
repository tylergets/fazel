#!/usr/bin/env python3
import argparse
import json
from pathlib import Path


def load(path):
    if not path.exists() or not path.stat().st_size:
        return []
    return json.loads(path.read_text())


def save(path, tasks):
    path.write_text(json.dumps(tasks, indent=2) + "\n")
