import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

HACK = Path(__file__).resolve().parent
ROOT = HACK.parent
HEADER = 'msgid ""\nmsgstr ""\n"Language: en\\n"\n'
CATALOG = "ui/apps/panel/src/locales/en/messages.po"
CRD = "manifests/00-crds/compute.cloudyfolks.io_images.yaml"
DOC = "docs/storage.md"


def entry(key, text, context=None):
    context = f'msgctxt "{context}"\n' if context else ""
    return f'{context}msgid "{key}"\nmsgstr "{text}"\n'


def catalog(*entries):
    return "\n".join((HEADER, *entries))


BASE = catalog(entry("b.one", "one"), entry("a.two", "two"))


def section(title, name):
    return f"## {title}\n\n| Field | Meaning |\n|---|---|\n| `{name}` | one |\n\n```sh\nkubectl get {name}\n```\n"


class MergeTest(unittest.TestCase):
    def merge(self, ours, theirs, base=BASE):
        with tempfile.TemporaryDirectory() as temp:
            paths = [Path(temp) / name for name in ("base", "ours", "theirs")]
            for path, text in zip(paths, (base, ours, theirs)):
                path.write_text(text, encoding="utf-8")
            done = subprocess.run(
                [sys.executable, str(HACK / "po_merge.py"), *map(str, paths)], capture_output=True, text=True,
            )
            return done.returncode, paths[1].read_text(encoding="utf-8")

    def assert_merges(self, ours, theirs, want, base=BASE):
        self.assertEqual(self.merge(ours, theirs, base), (0, want))

    def test_keeps_the_order_of_ours_and_places_new_entries_after_their_neighbour(self):
        ours = catalog(entry("b.one", "one"), entry("a.two", "two"), entry("c.ours", "ours"))
        theirs = catalog(entry("z.first", "first"), entry("b.one", "one"), entry("d.theirs", "theirs"),
                         entry("e.theirs", "more"), entry("a.two", "two"))
        self.assert_merges(ours, theirs, catalog(
            entry("z.first", "first"), entry("b.one", "one"), entry("d.theirs", "theirs"),
            entry("e.theirs", "more"), entry("a.two", "two"), entry("c.ours", "ours")))

    def test_takes_the_change_and_the_removal_of_one_side(self):
        ours = catalog(entry("b.one", "one, changed"), entry("a.two", "two"))
        theirs = catalog(entry("b.one", "one"))
        self.assert_merges(ours, theirs, catalog(entry("b.one", "one, changed")))
        self.assert_merges(theirs, ours, catalog(entry("b.one", "one, changed")))

    def test_the_same_change_on_both_sides_is_no_conflict(self):
        both = catalog(entry("b.one", "same"), entry("c.new", "new"))
        self.assert_merges(both, both, both)

    def test_keeps_the_header_of_ours(self):
        ours = BASE.replace("Language: en", "Language: en-ours")
        theirs = BASE.replace("Language: en", "Language: en-theirs")
        self.assert_merges(ours, theirs, ours)

    def test_a_context_is_part_of_the_key(self):
        ours = catalog(entry("open", "Open", "verb"))
        theirs = catalog(entry("open", "Opened", "state"))
        self.assert_merges(ours, theirs, catalog(entry("open", "Opened", "state"), entry("open", "Open", "verb")),
                           base=HEADER)

    def test_reads_a_text_of_several_lines(self):
        long = 'msgid ""\n"long."\n"key"\nmsgstr ""\n"first "\n"second"\n'
        self.assert_merges(catalog(long), catalog(long, entry("x", "x")), catalog(long, entry("x", "x")),
                           base=catalog(long))

    def test_two_different_texts_for_one_id_are_a_conflict(self):
        ours = catalog(entry("b.one", "from ours"), entry("a.two", "two"))
        theirs = catalog(entry("b.one", "from theirs"), entry("a.two", "two"))
        code, merged = self.merge(ours, theirs)
        self.assertEqual(code, 1)
        self.assertIn('<<<<<<< ours\nmsgid "b.one"\nmsgstr "from ours"\n=======\n'
                      'msgid "b.one"\nmsgstr "from theirs"\n>>>>>>> theirs\n', merged)

    def test_a_change_against_a_removal_is_a_conflict(self):
        ours = catalog(entry("b.one", "changed"), entry("a.two", "two"))
        theirs = catalog(entry("a.two", "two"))
        self.assertEqual(self.merge(ours, theirs)[0], 1)
        self.assertEqual(self.merge(theirs, ours)[0], 1)

    def test_an_id_twice_in_one_file_is_refused(self):
        twice = catalog(entry("b.one", "one"), entry("b.one", "other"))
        self.assertNotEqual(self.merge(twice, BASE)[0], 0)


class BranchMergeTest(unittest.TestCase):
    """Two branches that change the same catalogue, CRD and doc, merged as the train merges them."""

    def setUp(self):
        self.repo = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.git("init", "--quiet", "--initial-branch=main")
        for name in (".gitattributes", "hack/po_merge.py", "hack/doc_merge.py"):
            self.write(name, (ROOT / name).read_text(encoding="utf-8"))
        self.commit({CATALOG: BASE, CRD: "base: true\n", DOC: "# Storage\n\nOld sentence.\n"})

    def git(self, *args, check=True):
        env = {
            **os.environ, "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1",
            **{f"GIT_{role}_{field}": "test" for role in ("AUTHOR", "COMMITTER") for field in ("NAME", "EMAIL")},
        }
        return subprocess.run(["git", "-C", str(self.repo), *args], check=check, capture_output=True, text=True, env=env)

    def write(self, name, text):
        path = self.repo / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8")

    def commit(self, files):
        for name, text in files.items():
            self.write(name, text)
        self.git("add", "-A")
        self.git("commit", "--quiet", "-m", "test")

    def merge(self, ours, theirs, base=None):
        if base:
            self.commit(base)
        self.git("switch", "--quiet", "-c", "theirs")
        self.commit(theirs)
        self.git("switch", "--quiet", "main")
        self.commit(ours)
        return self.git(
            "-c", "merge.regen.driver=true",
            "-c", f"merge.union.driver={sys.executable} hack/doc_merge.py %O %A %B",
            "-c", f"merge.po.driver={sys.executable} hack/po_merge.py %O %A %B",
            "merge", "--no-ff", "--no-edit", "theirs", check=False,
        )

    def read(self, name):
        return (self.repo / name).read_text(encoding="utf-8")

    def test_merges_without_a_conflict(self):
        done = self.merge(
            {CATALOG: catalog(entry("b.one", "one"), entry("a.two", "two"), entry("c.ours", "ours")),
             CRD: "ours: true\n", DOC: "# Storage\n\nSentence of ours.\n"},
            {CATALOG: catalog(entry("b.one", "one"), entry("a.two", "two"), entry("d.theirs", "theirs")),
             CRD: "theirs: true\n", DOC: "# Storage\n\nSentence of theirs.\n"},
        )
        self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
        self.assertEqual(self.read(CATALOG), catalog(
            entry("b.one", "one"), entry("a.two", "two"), entry("d.theirs", "theirs"), entry("c.ours", "ours")))
        self.assertEqual(self.read(CRD), "ours: true\n")
        self.assertEqual(self.read(DOC), "# Storage\n\nSentence of ours.\nSentence of theirs.\n")

    def test_two_new_sections_of_a_doc_stay_whole(self):
        ours, theirs = section("Snapshots", "snapshot"), section("Quotas", "quota")
        start, end = "# Storage\n\nOld sentence.\n", "## Limits\n\nNone.\n"
        done = self.merge(
            {DOC: f"{start}\n{ours}", "docs/more.md": f"{start}\n{ours}\n{end}"},
            {DOC: f"{start}\n{theirs}", "docs/more.md": f"{start}\n{theirs}\n{end}"},
            {"docs/more.md": f"{start}\n{end}"},
        )
        self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
        self.assertEqual(self.read(DOC), f"{start}\n{ours}\n{theirs}")
        self.assertEqual(self.read("docs/more.md"), f"{start}\n{ours}\n{theirs}\n{end}")

    def test_the_same_new_section_of_a_doc_comes_once(self):
        doc = "# Storage\n\nOld sentence.\n\n" + section("Snapshots", "snapshot")
        done = self.merge({DOC: doc, CRD: "ours: true\n"}, {DOC: doc})
        self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
        self.assertEqual(self.read(DOC), doc)

    def test_two_texts_for_one_id_stop_the_merge(self):
        done = self.merge(
            {CATALOG: catalog(entry("b.one", "from ours"))}, {CATALOG: catalog(entry("b.one", "from theirs"))},
        )
        self.assertNotEqual(done.returncode, 0)
        self.assertEqual(self.git("diff", "--name-only", "--diff-filter=U").stdout.split(), [CATALOG])


if __name__ == "__main__":
    unittest.main()
