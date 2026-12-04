#!/usr/bin/env python3
"""set-nameservers.py SERVERS [FILE]: make FILE's nameservers SERVERS
(comma-separated), in that order (urbforge/urbex-cli#182).

FILE is /etc/resolv.conf by default. The nameserver lines are replaced
where they are - inside Proxmox's "# --- BEGIN PVE ---" block, where
Proxmox writes them when the LXC starts - and every other line (search,
comments) is kept. Prints "changed" when it wrote the file, nothing when
the nameservers were right already, "link" when FILE is a symbolic link
(a VM's, managed by its own resolver), which it leaves alone. The file
is written over, not replaced: a bind-mounted one (a container's) can't
be.
"""

import os
import sys

END_PVE = "# --- END PVE ---"


def is_nameserver(line):
    return line.split()[:1] == ["nameserver"]


def rewrite(text, servers):
    """text with servers as its nameservers, or None if they are already."""
    lines = text.splitlines()
    have = [l.split()[1] for l in lines if is_nameserver(l) and len(l.split()) > 1]
    if have == servers:
        return None
    wanted = ["nameserver " + s for s in servers]
    out, placed = [], False
    for line in lines:
        if is_nameserver(line):
            if not placed:
                out += wanted
                placed = True
            continue
        if line.strip() == END_PVE and not placed:
            out += wanted
            placed = True
        out.append(line)
    if not placed:
        out += wanted
    return "\n".join(out) + "\n"


def main():
    servers = [s for s in sys.argv[1].split(",") if s]
    path = sys.argv[2] if len(sys.argv) > 2 else "/etc/resolv.conf"
    if not servers:
        return
    if os.path.islink(path):
        print("link")
        return
    with open(path) as f:
        new = rewrite(f.read(), servers)
    if new is None:
        return
    with open(path, "w") as f:
        f.write(new)
    print("changed")


if __name__ == "__main__":
    main()
