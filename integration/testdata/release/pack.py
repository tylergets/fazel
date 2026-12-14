"""Package release files in a reproducible, uncompressed ZIP archive."""
import sys
from pathlib import Path
from zipfile import ZipFile, ZipInfo


with ZipFile(sys.stdout.buffer, "w") as archive:
    for path in map(Path, sys.argv[1:]):
        archive.writestr(ZipInfo(path.name), path.read_bytes())
