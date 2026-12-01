#!/usr/bin/env python3
"""Tests of set-nameservers.py (urbforge/urbex-cli#182). Run by 'mise run test'."""

import importlib.util
import os
import subprocess
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "..", "..", "platform", "ansible", "roles", "common", "files", "set-nameservers.py")
spec = importlib.util.spec_from_file_location("setns", SCRIPT)
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)

PVE = """# --- BEGIN PVE ---
search lan
nameserver 192.168.1.202
nameserver 192.168.1.1
# --- END PVE ---
"""


class SetNameserversTest(unittest.TestCase):
    def test_replaced_inside_proxmox_block(self):
        self.assertEqual(m.rewrite(PVE, ["192.168.1.202"]),
                         "# --- BEGIN PVE ---\nsearch lan\nnameserver 192.168.1.202\n# --- END PVE ---\n")

    def test_right_already(self):
        self.assertIsNone(m.rewrite(PVE, ["192.168.1.202", "192.168.1.1"]))

    def test_moved_out_by_an_older_run_goes_back_in(self):
        old = "# --- BEGIN PVE ---\nsearch lan\n# --- END PVE ---\nnameserver 192.168.1.202\n"
        self.assertIsNone(m.rewrite(old, ["192.168.1.202"]))  # right already: left alone

    def test_restart_after_an_older_run_leaves_one_of_each(self):
        # Proxmox puts its nameservers back in its block; the line an
        # older run wrote after it stays: the duplicate goes.
        dup = "# --- BEGIN PVE ---\nsearch lan\nnameserver 192.168.1.202\n# --- END PVE ---\nnameserver 192.168.1.202\n"
        self.assertEqual(m.rewrite(dup, ["192.168.1.202"]),
                         "# --- BEGIN PVE ---\nsearch lan\nnameserver 192.168.1.202\n# --- END PVE ---\n")

    def test_no_nameserver_goes_before_the_block_end(self):
        self.assertEqual(m.rewrite("# --- BEGIN PVE ---\nsearch lan\n# --- END PVE ---\n", ["10.0.0.2"]),
                         "# --- BEGIN PVE ---\nsearch lan\nnameserver 10.0.0.2\n# --- END PVE ---\n")

    def test_plain_file(self):
        self.assertEqual(m.rewrite("nameserver 1.1.1.1\nsearch x\n", ["10.0.0.2"]), "nameserver 10.0.0.2\nsearch x\n")
        self.assertEqual(m.rewrite("search x\n", ["10.0.0.2"]), "search x\nnameserver 10.0.0.2\n")

    def run_script(self, *args):
        return subprocess.run([sys.executable, SCRIPT, *args], capture_output=True, text=True, check=True).stdout.strip()

    def test_writes_in_place_once(self):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "resolv.conf")
            with open(path, "w") as f:
                f.write(PVE)
            inode = os.stat(path).st_ino
            self.assertEqual(self.run_script("192.168.1.202", path), "changed")
            self.assertEqual(os.stat(path).st_ino, inode, "the file should be written over, not replaced")
            self.assertEqual(self.run_script("192.168.1.202", path), "")

    def test_leaves_a_link(self):
        with tempfile.TemporaryDirectory() as d:
            target, link = os.path.join(d, "stub"), os.path.join(d, "resolv.conf")
            with open(target, "w") as f:
                f.write("nameserver 127.0.0.53\n")
            os.symlink(target, link)
            self.assertEqual(self.run_script("10.0.0.2", link), "link")
            self.assertEqual(open(target).read(), "nameserver 127.0.0.53\n")


if __name__ == "__main__":
    unittest.main()
