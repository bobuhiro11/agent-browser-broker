"""Update the tap from the archives downloaded from a published GitHub release."""

import argparse
import hashlib
import re
from pathlib import Path

VERSION = r"(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)"
RELEASE_BLOCK = re.compile(r"(?m)^  # BEGIN RELEASE\n[\s\S]*?^  # END RELEASE$")


def version_parts(version):
    return tuple(map(int, version.split(".")))


def update(formula, repository, tag, archives):
    if not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", repository):
        raise ValueError("expected a GitHub owner/repository pair")
    if not re.fullmatch("v" + VERSION, tag):
        raise ValueError("expected a stable vMAJOR.MINOR.PATCH tag")

    text = formula.read_text(encoding="utf-8")
    blocks = list(RELEASE_BLOCK.finditer(text))
    if len(blocks) != 1:
        raise ValueError("expected one release block in the formula")

    version = tag[1:]
    current = re.search(r'^  version "(' + VERSION + r')"$', blocks[0].group(), re.M)
    if current and version_parts(current[1]) > version_parts(version):
        print(f"Formula already tracks a newer release ({current[1]})")
        return

    homepage = f"https://github.com/{repository}"
    lines = ["  # BEGIN RELEASE", f'  homepage "{homepage}"', f'  version "{version}"']
    for arch, condition in (("arm64", "on_arm"), ("amd64", "on_intel")):
        name = f"agent-browser-broker-darwin-{arch}.tar.gz"
        with (archives / name).open("rb") as archive:
            checksum = hashlib.file_digest(archive, "sha256").hexdigest()
        lines += [
            "",
            f"  {condition} do",
            f'    url "{homepage}/releases/download/{tag}/{name}"',
            f'    sha256 "{checksum}"',
            "  end",
        ]
    lines.append("  # END RELEASE")
    formula.write_text(RELEASE_BLOCK.sub("\n".join(lines), text), encoding="utf-8")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("formula", type=Path)
    parser.add_argument("repository")
    parser.add_argument("tag")
    parser.add_argument("archives", type=Path)
    args = parser.parse_args()
    update(args.formula, args.repository, args.tag, args.archives)
