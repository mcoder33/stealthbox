"""Synthetic Git integration tests for the autonomous project entry points."""
from concurrent.futures import ThreadPoolExecutor
import json
import os
import runpy
from pathlib import Path
import subprocess
import tempfile
import unittest

HELPER = Path(__file__).resolve().parents[2] / "tools" / "stealthbox-project"


class AutonomousProjects(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory(prefix="stealthbox-project-test-")
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name).resolve()
        self.store = self.root / "vm" / ".stealthbox-projects"
        self.published = self.root / "published.git"
        self.seed = self.root / "seed"
        self.git(self.root, "init", "-q", "--bare", "-b", "main", str(self.published))
        self.git(self.root, "clone", "-q", self.published.as_uri(), str(self.seed))
        self.git(self.seed, "config", "user.name", "Synthetic Author")
        self.git(self.seed, "config", "user.email", "author@example.invalid")
        (self.seed / "tracked.txt").write_text("published\n")
        self.git(self.seed, "add", ".")
        self.git(self.seed, "commit", "-qm", "publish fixture")
        self.git(self.seed, "push", "-q", "origin", "main")

    def git(self, cwd, *args):
        return subprocess.check_output(["git", "-C", cwd, *args], stderr=subprocess.PIPE).decode().strip()

    def server(self, action, *args, patch=None, ok=True):
        result = subprocess.run(
            [HELPER, "_server", "--root", self.store, action, *args],
            input=patch or b"", capture_output=True,
        )
        if not ok:
            self.assertNotEqual(result.returncode, 0, result.stdout)
            return result.stderr.decode()
        self.assertEqual(result.returncode, 0, result.stderr.decode())
        return json.loads(result.stdout)

    def new(self, *args, **kwargs):
        return self.server("new", self.published.as_uri(), *args, **kwargs)

    def snapshot(self, config):
        helper = runpy.run_path(str(HELPER))
        return helper["local_snapshot"](self.seed, helper["load_workspace"](config))

    def test_four_distinct_starts_and_resume(self):
        first = self.new()
        first_checkout = Path(first["checkout"])
        (first_checkout / "vm-only.txt").write_text("keep me\n")
        self.git(first_checkout, "add", "vm-only.txt")
        resumed = self.server("resume", first["id"])
        self.assertEqual(resumed, first)
        self.assertEqual(self.server("list"), [first])
        second, third, fourth, fifth = [self.new() for _ in range(4)]
        self.assertEqual([row["storage"] for row in (first, second, third, fourth, fifth)],
                         ["standalone", "standalone", "standalone", "reusable", "reusable"])
        self.assertNotEqual(fourth["id"], fifth["id"])
        self.assertEqual(Path(fourth["checkout"]).parent, Path(fifth["checkout"]).parent)
        self.assertEqual(self.git(Path(fourth["checkout"]), "branch", "--show-current"),
                         "stealthbox/" + fourth["id"])
        self.assertEqual(self.git(first_checkout, "status", "--porcelain"), "A  vm-only.txt")

    def test_new_reads_origin_and_resume_needs_neither_origin_nor_mac(self):
        first = self.new()
        (self.seed / "tracked.txt").write_text("new origin\n")
        self.git(self.seed, "add", ".")
        self.git(self.seed, "commit", "-qm", "advance main")
        self.git(self.seed, "push", "-q", "origin", "main")
        second = self.new()
        self.assertNotEqual(first["base"], second["base"])
        self.assertEqual((Path(second["checkout"]) / "tracked.txt").read_text(), "new origin\n")
        self.published.rename(self.root / "offline.git")
        self.assertEqual(self.server("resume", first["id"]), first)
        self.new(ok=False)
        self.assertEqual(len(self.server("list")), 2)

    def test_failed_snapshot_does_not_count_and_isolated_new_remains_usable(self):
        base = self.git(self.seed, "rev-parse", "HEAD")
        self.assertIn("apply", self.new("--base", base, patch=b"invalid patch", ok=False))
        self.assertEqual(self.server("list"), [])
        self.assertEqual(self.new()["storage"], "standalone")

    def test_failed_fourth_does_not_leave_reusable_repo_and_concurrent_starts_count_once(self):
        prior = [self.new() for _ in range(3)]
        project = self.store / prior[-1]["project"]
        self.new("--base", prior[-1]["base"], patch=b"invalid patch", ok=False)
        self.assertFalse((project / "repo").exists())
        with ThreadPoolExecutor(max_workers=2) as executor:
            starts = list(executor.map(lambda _: self.new(), range(2)))
        self.assertEqual(len(self.server("list")), 5)
        self.assertEqual([entry["storage"] for entry in starts], ["reusable", "reusable"])
        self.assertNotEqual(starts[0]["checkout"], starts[1]["checkout"])

    def test_local_patch_keeps_untracked_and_filters_secrets_and_local_state(self):
        config = self.root / "config.json"
        config.write_text(json.dumps({"workspace": {
            "local_root": str(self.root), "source_excludes": ["seed/private"],
        }}))
        (self.seed / "tracked.txt").write_text("unpublished commit\n")
        (self.seed / ".env.local").write_text("local secret\n")
        self.git(self.seed, "add", "tracked.txt", ".env.local")
        self.git(self.seed, "commit", "-qm", "local changes")
        (self.seed / "tracked.txt").write_text("working copy\n")
        (self.seed / "untracked.txt").write_text("new file\n")
        (self.seed / "private").mkdir()
        (self.seed / "private" / "private.txt").write_text("filtered\n")
        (self.seed / "linked").symlink_to(self.seed / ".env.local")
        base, patch = self.snapshot(config)
        self.assertNotIn(b"local secret", patch)
        self.assertNotIn(b"filtered", patch)
        self.assertNotIn(b"linked", patch)
        task = self.new("--base", base, patch=patch)
        checkout = Path(task["checkout"])
        self.assertEqual((checkout / "tracked.txt").read_text(), "working copy\n")
        self.assertEqual((checkout / "untracked.txt").read_text(), "new file\n")
        self.assertFalse((checkout / ".env.local").exists())
        self.assertIn("?? untracked.txt", self.git(self.seed, "status", "--porcelain"))


    def test_vm_checkout_is_selected_from_cwd_without_mac(self):
        config = self.root / "vm-config.json"
        config.write_text(json.dumps({"workspace": {"vm_root": str(self.root / "vm")}}))
        first = self.new()
        reply = subprocess.check_output([HELPER, "--config", config, "resume", "--no-attach"],
                                        cwd=first["checkout"], text=True)
        self.assertIn(first["id"], reply)
        rejected = subprocess.run([HELPER, "--config", config, "new", "--no-attach", "--source", "mac"],
                                  cwd=first["checkout"], capture_output=True, text=True)
        self.assertNotEqual(rejected.returncode, 0)
        self.assertEqual(self.server("list"), [first])

    def test_snapshot_copies_safe_links_and_type_changes(self):
        config = self.root / "config.json"
        config.write_text(json.dumps({"workspace": {
            "local_root": str(self.root), "source_safe_links": True,
            "source_excludes": ["seed/private"],
        }}))
        (self.seed / "replace").mkdir()
        (self.seed / "replace" / "published.txt").write_text("old file\n")
        (self.seed / ".gitignore").write_text("ignored.txt\n")
        self.git(self.seed, "add", ".")
        self.git(self.seed, "commit", "-qm", "published directory")
        self.git(self.seed, "push", "-q", "origin", "main")
        (self.seed / "replace" / "published.txt").unlink()
        (self.seed / "replace").rmdir()
        (self.seed / "replace").symlink_to("tracked.txt")
        (self.seed / "broken").symlink_to("missing")
        (self.seed / "ignored.txt").write_text("ignored\n")
        (self.seed / "link-ignored").symlink_to("ignored.txt")
        (self.seed / "private").symlink_to("tracked.txt")
        (self.seed / "link-private").symlink_to("private")
        base, patch = self.snapshot(config)
        # The published directory was replaced by a link to a published file.
        checkout = Path(self.new("--base", base, patch=patch)["checkout"])
        self.assertEqual(os.readlink(checkout / "replace"), "tracked.txt")
        self.assertFalse(os.path.lexists(checkout / "broken"))
        self.assertFalse(os.path.lexists(checkout / "link-ignored"))
        self.assertFalse(os.path.lexists(checkout / "link-private"))

    def test_launcher_dispatch_and_direct_transport(self):
        remote_dir = self.root / "remote"
        (remote_dir / "bin").mkdir(parents=True)
        (remote_dir / "bin" / "stealthbox-project").symlink_to(HELPER)
        config = self.root / "config.json"
        config.write_text(json.dumps({"workspace": {
            "local_root": str(self.root), "vm_root": str(self.root / "vm"),
            "remote_dir": str(remote_dir), "host": "synthetic-vm",
        }}))
        direct_config = self.root / "direct.conf"
        (self.root / "stealthbox-project-direct").write_text(
            f'#!/bin/sh\ncat "{direct_config}"\n',
        )
        direct_config.write_text(str(direct_config) + "\n")
        (self.root / "stealthbox").write_text('#!/bin/sh\nprintf "legacy %s\\n" "$1"\n')
        (self.root / "ssh").write_text("""#!/usr/bin/env python3
import json
import os
import sys
with open(os.environ["PROJECT_TEST_TRACE"], "a") as trace:
    print(json.dumps(sys.argv[1:]), file=trace)
if " attach " in sys.argv[-1]:
    sys.exit(0)
os.execl("/bin/sh", "sh", "-c", sys.argv[-1])
""")
        for name in ("stealthbox-project-direct", "stealthbox", "ssh"):
            (self.root / name).chmod(0o700)
        trace = self.root / "trace"
        env = dict(os.environ, STEALTHBOX_CONFIG=str(config), STEALTHBOX_WORK_DIR=str(self.root),
                   PATH=str(self.root) + os.pathsep + os.environ["PATH"], PROJECT_TEST_TRACE=str(trace))
        launcher = HELPER.with_name("stealthbox-work")
        self.assertEqual(subprocess.check_output([launcher], cwd=self.root, env=env, text=True), "legacy connect\n")
        self.assertFalse(trace.exists())
        result = subprocess.check_output(
            [launcher, "project", "new", "--direct", "--no-attach"], cwd=self.seed, env=env, text=True,
        )
        rows = self.server("list")
        self.assertEqual(len(rows), 1)
        self.assertIn(rows[0]["id"], result)
        commands = [json.loads(line) for line in trace.read_text().splitlines()]
        self.assertEqual(len(commands), 2)
        for command in commands:
            self.assertEqual(command[command.index("-F") + 1], str(direct_config))
            self.assertIn("synthetic-vm", command)

        resumed = subprocess.check_output([launcher, "--direct"], cwd=self.seed, env=env, text=True)
        self.assertIn(rows[0]["id"], resumed)
        self.assertEqual(self.server("list"), rows)
        reattach = [json.loads(line)[-1] for line in trace.read_text().splitlines()[2:]]
        self.assertEqual(len(reattach), 3)
        self.assertIn(" attach ", reattach[-1])

    def test_git_origin_url_rewrite_is_respected(self):
        gitconfig = self.root / "gitconfig"
        self.git(self.root, "config", "--file", str(gitconfig),
                 f"url.{self.published.as_uri()}.insteadOf", "ssh://git@invalid.example:2222/group/repo.git")
        result = subprocess.run(
            [HELPER, "_server", "--root", self.store, "new", "ssh://git@invalid.example:2222/group/repo.git"],
            capture_output=True, text=True, env=dict(os.environ, GIT_CONFIG_GLOBAL=str(gitconfig)),
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout)["origin"], "ssh://git@invalid.example:2222/group/repo.git")


    def test_snapshot_refuses_type_change_that_would_include_excluded_diff(self):
        config = self.root / "config.json"
        config.write_text(json.dumps({"workspace": {"local_root": str(self.root)}}))
        (self.seed / "directory").mkdir()
        secret = self.seed / "directory" / ".env.synthetic"
        secret.write_text("synthetic credential\n")
        self.git(self.seed, "add", ".")
        self.git(self.seed, "commit", "-qm", "publish excluded fixture")
        self.git(self.seed, "push", "-q", "origin", "main")
        secret.unlink()
        (self.seed / "directory").rmdir()
        (self.seed / "directory").write_text("new regular file\n")
        helper = runpy.run_path(str(HELPER))
        with self.assertRaisesRegex(helper["ProjectError"], "исключённый путь"):
            helper["local_snapshot"](self.seed, helper["load_workspace"](config))



if __name__ == "__main__":
    unittest.main()
