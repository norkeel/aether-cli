#!/usr/bin/env python3
"""Write the notices of the third-party code built into norkeel for a target.

Usage: scripts/third-party-licenses.py <rust-target> <output-file>

The release binary is statically linked, so the licenses of the crates it is
built from (and of musl libc on the Linux targets) ship with it. Run it after
`cargo build`, which has fetched every crate's source: the license files are
read from there. Dev-dependencies are left out, as they are not in the binary.
"""

import hashlib
import json
import os
import subprocess
import sys

LICENSE_PREFIXES = ("license", "licence", "copying", "copyright", "notice", "unlicense")

# musl's COPYRIGHT file states the standard MIT license for musl as a whole.
MUSL = """musl libc (statically linked into the Linux builds)
License: MIT
Source: https://musl.libc.org/

Copyright © 2005-2020 Rich Felker, et al.

Permission is hereby granted, free of charge, to any person obtaining
a copy of this software and associated documentation files (the
"Software"), to deal in the Software without restriction, including
without limitation the rights to use, copy, modify, merge, publish,
distribute, sublicense, and/or sell copies of the Software, and to
permit persons to whom the Software is furnished to do so, subject to
the following conditions:

The above copyright notice and this permission notice shall be
included in all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF
MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT.
IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY
CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT,
TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
"""

RULE = "=" * 78


def shipped_packages(target):
    """The packages norkeel is built from for `target`, without the root."""
    out = subprocess.run(
        ["cargo", "metadata", "--locked", "--format-version", "1", "--filter-platform", target],
        check=True,
        capture_output=True,
        text=True,
    ).stdout
    meta = json.loads(out)
    nodes = {n["id"]: n for n in meta["resolve"]["nodes"]}
    root = meta["resolve"]["root"]
    seen, todo = set(), [root]
    while todo:
        pid = todo.pop()
        if pid in seen:
            continue
        seen.add(pid)
        for dep in nodes[pid]["deps"]:
            if any(k["kind"] in (None, "build") for k in dep["dep_kinds"]):
                todo.append(dep["pkg"])
    seen.discard(root)
    pkgs = [p for p in meta["packages"] if p["id"] in seen]
    return sorted(pkgs, key=lambda p: (p["name"], p["version"]))


def license_files(pkg):
    """The license and notice files at the top of the package's source."""
    d = os.path.dirname(pkg["manifest_path"])
    names = sorted(f for f in os.listdir(d) if f.lower().startswith(LICENSE_PREFIXES))
    return [os.path.join(d, f) for f in names if os.path.isfile(os.path.join(d, f))]


def main():
    if len(sys.argv) != 3:
        sys.exit(__doc__.strip())
    target, dest = sys.argv[1], sys.argv[2]
    parts = [
        "Third-party software in norkeel",
        "",
        f"The norkeel binary for {target} contains the software listed below,",
        "under the licenses given. norkeel itself is under the Apache License 2.0",
        "(see LICENSE).",
    ]
    if "musl" in target:
        parts += ["", RULE, MUSL.rstrip()]
    printed = {}
    for pkg in shipped_packages(target):
        name, version = pkg["name"], pkg["version"]
        parts += ["", RULE, f"{name} {version}"]
        parts.append(f"License: {pkg.get('license') or 'see the files below'}")
        parts.append(f"Source: https://crates.io/crates/{name}/{version}")
        if pkg.get("repository"):
            parts.append(f"Repository: {pkg['repository']}")
        files = license_files(pkg)
        if not files:
            parts += ["", "(The package ships no license file; its license is the one named above.)"]
        for f in files:
            with open(f, encoding="utf-8", errors="replace") as fh:
                text = fh.read().strip()
            key = hashlib.sha256(text.encode()).hexdigest()
            parts += ["", f"--- {os.path.basename(f)} ---"]
            if key in printed:
                parts.append(f"(The same text as {printed[key]} above.)")
            else:
                printed[key] = f"{os.path.basename(f)} of {name} {version}"
                parts.append(text)
    with open(dest, "w", encoding="utf-8", newline="\n") as fh:
        fh.write("\n".join(parts) + "\n")


if __name__ == "__main__":
    main()
