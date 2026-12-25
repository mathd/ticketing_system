"""Plant each wrong pipeline step and require its refusal, without a board or GitHub.

python3 -B -m unittest discover -s .claude/skills/sdlc-ticket/tests -v
"""

import contextlib
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

TESTS = Path(__file__).resolve().parent
sys.path[:0] = [str(TESTS.parent / "scripts"), str(TESTS)]
import step_check  # noqa: E402
from test_review_round import POLICY, record, sprint_record  # noqa: E402

PLAN = "plan-review"
STOP_AT = "2026-12-22T08:00:00-05:00"
ANSWER_AT = "2026-12-22T08:55:25-05:00"
GUIDE = "<!-- sdlc:stage=ai-review kind=review-guide -->"


def note(stage, kind, value=None):
    body = f"<!-- sdlc:stage={stage} kind={kind} -->\nText.\n"
    if value is not None:
        body += f"\n```json\n{json.dumps(value, indent=1)}\n```\n"
    return {"stage": stage, "kind": kind, "body": body}


def review(severity=None, number=1, stage=PLAN):
    return note(stage, "review", record(severity, number, stage))


def initial(number=1, stage=PLAN):
    return note(stage, "summary", record(None, number, stage)["results"][0])


def council(number, stage=PLAN):
    return note(stage, "review", {"council": {"stage": stage, "round": number}})


def blocker(stage=PLAN, number=4, at=STOP_AT):
    return note(
        stage, "blocker", {"stop": {"stage": stage, "round": number, "at": at}}
    )


def answer(*allows, stage=PLAN, **fields):
    value = {
        "stage": stage,
        "allows": list(allows),
        "owner": "Owner",
        "answer": "Yes",
        "at": ANSWER_AT,
        **fields,
    }
    return note(stage, "decision", {"ownerAnswer": value})


STOPPED = [*(review(number=n) for n in (1, 2, 3)), review("High", 4)]


class StopTests(unittest.TestCase):
    def test_after_stop_each_step_needs_a_blocker_and_an_owner_answer(self):
        steps = {
            "review": lambda c: step_check.check_review(c, PLAN, 5, POLICY),
            "council": lambda c: step_check.check_council(c, PLAN, 1, POLICY),
            "building": lambda c: step_check.check_stop(c, PLAN, "building", POLICY),
        }
        extended = answer(*steps, reviewThrough=5)
        for step, check in steps.items():
            with self.subTest(step=step):
                check([*STOPPED, blocker(), extended])
                early = "through round 4" if step == "review" else "no blocker record"
                for comments, reason in (
                    (STOPPED, early),
                    ([*STOPPED, extended], "no blocker record"),
                    ([*STOPPED, extended, blocker()], "no owner answer"),
                    ([*STOPPED, blocker(number=3), extended], "no blocker record"),
                    (
                        [*STOPPED[:3], blocker(), STOPPED[3], extended],
                        "no blocker record",
                    ),
                    (
                        [*STOPPED, blocker(), answer("other", reviewThrough=5)],
                        f"does not allow {step}",
                    ),
                    (
                        [*STOPPED, blocker(at="2026-12-23T00:00:00Z"), extended],
                        "older than the STOP",
                    ),
                ):
                    with self.assertRaisesRegex(ValueError, reason):
                        check(comments)

    def test_an_answer_for_another_stage_does_not_count(self):
        comments = [*STOPPED, blocker(), answer("building", stage="ai-review")]
        with self.assertRaisesRegex(ValueError, "no owner answer"):
            step_check.check_stop(comments, PLAN, "building", POLICY)

    def test_a_new_stop_needs_a_new_answer(self):
        comments = [
            *STOPPED,
            blocker(),
            answer("review", "building", reviewThrough=5),
            review("High", 5),
        ]
        with self.assertRaisesRegex(ValueError, "round 5 returned STOP"):
            step_check.check_stop(comments, PLAN, "building", POLICY)

    def test_an_extended_budget_makes_the_next_high_finding_a_repeat(self):
        comments = [
            *STOPPED,
            blocker(),
            answer("review", reviewThrough=6),
            review("High", 5),
        ]
        step_check.check_review(comments, PLAN, 6, POLICY)
        with self.assertRaisesRegex(ValueError, "REVIEW_AGAIN, not HUMAN_REVIEW"):
            step_check.check_stop(comments, PLAN, "building", POLICY)

    def test_the_normal_path_needs_no_answer(self):
        step_check.check_review([], PLAN, 1, POLICY)
        step_check.check_review([review("High")], PLAN, 2, POLICY)
        step_check.check_stop([review()], PLAN, "building", POLICY)
        step_check.check_stop([], PLAN, "building", POLICY)

    def test_a_restarted_or_unposted_round_is_refused(self):
        for comments, number in ((STOPPED, 1), ([], 2)):
            with self.assertRaisesRegex(ValueError, "the next plan-review round is"):
                step_check.check_review(comments, PLAN, number, POLICY)

    def test_an_unreadable_review_record_is_refused(self):
        with self.assertRaisesRegex(ValueError, "no readable round"):
            step_check.check_stop([note(PLAN, "review")], PLAN, "building", POLICY)

    def test_an_area_can_finish_the_round_that_another_area_stopped(self):
        stage = "sprint-review"
        first = sprint_record("implementation")
        first["results"][1]["verdict"] = "BLOCKED"
        comments = [note(stage, "review", first)]
        step_check.check_review(comments, stage, 1, POLICY, "verification")
        comments.append(note(stage, "review", sprint_record("verification")))
        for area in ("verification", "documentation"):
            with self.assertRaisesRegex(ValueError, "no blocker record"):
                step_check.check_review(comments, stage, 2, POLICY, area)
        for area, number in (("verification", 1), ("documentation", 3)):
            with self.assertRaisesRegex(ValueError, "the next sprint-review round is"):
                step_check.check_review(comments, stage, number, POLICY, area)

    def test_a_council_has_three_rounds(self):
        done = [council(n) for n in (1, 2, 3)]
        step_check.check_council(done[:2], PLAN, 3, POLICY)
        with self.assertRaisesRegex(ValueError, "limited to round 3"):
            step_check.check_council(done, PLAN, 4, POLICY)
        with self.assertRaisesRegex(ValueError, "post each council record"):
            step_check.check_council(done[:1], PLAN, 3, POLICY)
        more = [*done, answer("council", councilThrough=4)]
        step_check.check_council(more, PLAN, 4, POLICY)


class ReportTests(unittest.TestCase):
    def test_the_report_counts_the_planted_steps(self):
        comments = [
            initial(),
            review("High"),
            *(item for n in (2, 3) for item in (initial(n), review(number=n))),
            review("High", 4),
            council(1),
            note("coding", "summary"),
            blocker(),
            answer("council"),
        ]
        merged = {"key": "TKT-1", "pr": {"state": "merged"}, "comments": comments}
        ledger = [
            {"key": "TKT-1", "step": "review", "stage": PLAN, "round": 1, "area": None,
             "result": "ALLOWED"},
            {"key": "TKT-1", "step": "push", "stage": None, "round": None, "area": None,
             "result": "REFUSED"},
            {"key": "TKT-2", "step": "merge", "stage": "ai-review", "round": None,
             "area": None, "result": "ALLOWED"},
        ]  # fmt: skip
        found = step_check.report([merged], ledger, POLICY)
        item = found["notes"]["TKT-1"]
        self.assertEqual(
            [entry["step"][0] for entry in item["early"]], ["council", "building"]
        )
        self.assertEqual(item["initialNotPosted"], [["audit", PLAN, 4, None]])
        self.assertEqual(found["refused"], 1)
        # 4 reviews, 4 audits, council, building, push and merge; one has a receipt.
        self.assertEqual(found["missingReceipts"], 11)
        self.assertEqual(
            item["stopToAnswer"], [{"stage": PLAN, "round": 4, "seconds": 3325}]
        )

    def test_an_open_stop_has_no_wait_time(self):
        self.assertIsNone(step_check.stop_waits([blocker()])[0]["seconds"])


class CommandTests(unittest.TestCase):
    """Run the real gate reader on a throwaway repository, with a planted `gh`."""

    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        base = Path(scratch.name)
        self.root, self.ledger = base / "repo", base / "steps.jsonl"
        (self.root / "scripts").mkdir(parents=True)
        gate = Path(__file__).resolve().parents[4] / "scripts/gate.sh"
        (self.root / "scripts/gate.sh").write_bytes(gate.read_bytes())
        (self.root / "scripts/gate.sh").chmod(0o755)
        (self.root / ".gitignore").write_text(".gate.*\n")
        self.git("init", "-q")
        self.commit()
        self.config = base / "config.json"
        self.config.write_text(
            json.dumps(
                {
                    "review": POLICY,
                    "code": {"gateVerdict": ".gate.verdict"},
                    "sprints": {"vault": "v"},
                }
            )
        )
        self.verdict()
        self.view = {"headRefOid": self.head, "comments": [{"body": GUIDE}]}
        self.checks = [{"name": "check", "bucket": "pass"}]
        self.gh = base / "bin/gh"
        self.gh.parent.mkdir()
        self.comments = []

    def git(self, *args):
        done = subprocess.run(
            ["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid",
             "-c", "commit.gpgsign=false", *args],
            cwd=self.root, capture_output=True, text=True, check=True,
        )  # fmt: skip
        return done.stdout.strip()

    def commit(self):
        self.git("add", "-A")
        self.git("commit", "-q", "--allow-empty", "-m", "x")
        self.head = self.git("rev-parse", "HEAD")

    def verdict(self, word="PASS", head=None, tree=None):
        digest = subprocess.run(
            [str(self.root / "scripts/gate.sh"), "--digest"],
            cwd=self.root, capture_output=True, text=True, check=True,
        ).stdout.strip()  # fmt: skip
        (self.root / ".gate.verdict").write_text(
            f"{word} exit=0 head={head or self.head} tree={tree or digest} log=x\n"
        )

    def check(self, step, *extra):
        self.gh.write_text(
            "#!/bin/sh\ncase \"$2\" in\n"
            f"view) echo '{json.dumps(self.view)}';;\n"
            f"checks) echo '{json.dumps(self.checks)}'; exit 8;;\nesac\n"
        )
        self.gh.chmod(0o755)
        argv = ["step_check.py", step, "TKT-1", "--ledger", str(self.ledger)]
        argv += ["--config", str(self.config), "--root", str(self.root), *extra]
        found = {"key": "TKT-1", "comments": self.comments}
        path = f"{self.gh.parent}{os.pathsep}{os.environ['PATH']}"
        output = io.StringIO()
        with (
            mock.patch.object(sys, "argv", argv),
            mock.patch.object(step_check, "fetch", return_value=found),
            mock.patch.dict(os.environ, {"PATH": path}),
            contextlib.redirect_stdout(output),
        ):
            code = step_check.main()
        last = json.loads(self.ledger.read_text().splitlines()[-1])
        self.assertEqual(last["result"], "REFUSED" if code else "ALLOWED")
        return output.getvalue().strip()

    def test_push_and_merge_need_a_pass_for_the_exact_revision(self):
        for step, extra in (("push", ()), ("merge", ("--pr", "7"))):
            with self.subTest(step=step):
                self.assertEqual(self.check(step, *extra), "ALLOWED")
                (self.root / ".gate.lock").touch()
                self.assertIn("still running", self.check(step, *extra))
                (self.root / ".gate.lock").unlink()
                for planted, reason in (
                    ({"word": "FAIL"}, "not PASS"),
                    ({"word": "PART-PASS"}, "not PASS"),
                    ({"head": "0" * 40}, "not for"),
                    ({"tree": "0" * 40}, "another tree"),
                ):
                    self.verdict(**planted)
                    self.assertIn(reason, self.check(step, *extra))
                (self.root / ".gate.verdict").unlink()
                self.assertIn("missing", self.check(step, *extra))
                self.verdict()
                (self.root / "new.txt").touch()
                self.assertIn("not committed", self.check(step, *extra))
                (self.root / "new.txt").unlink()

    def test_merge_needs_the_guide_and_the_hosted_checks_on_the_same_head(self):
        self.view["comments"] = [{"body": "Looks good."}]
        self.assertIn("review guide", self.check("merge", "--pr", "7"))
        self.view["comments"] = [{"body": GUIDE}]
        for checks, reason in (
            ([], "no required hosted check"),
            ([{"name": "check", "bucket": "pending"}], "have not passed: check"),
            ([{"name": "check", "bucket": "fail"}], "have not passed: check"),
        ):
            self.checks = checks
            self.assertIn(reason, self.check("merge", "--pr", "7"))
        self.checks = [{"name": "check", "bucket": "pass"}]
        self.view["headRefOid"] = "0" * 40
        self.assertIn("pull request head", self.check("merge", "--pr", "7"))
        self.view["headRefOid"] = self.head
        self.comments = [review("High", 1, "ai-review")]
        self.assertIn("REVIEW_AGAIN", self.check("merge", "--pr", "7"))

    def test_an_audit_needs_the_posted_initial_result(self):
        args = ("--stage", PLAN, "--round", "1", "--artifact", "base:a/head:b")
        self.assertIn("not on the board", self.check("audit", *args))
        self.comments = [initial()]
        self.assertEqual(self.check("audit", *args), "ALLOWED")
        for wrong in (
            ("--stage", "ai-review", *args[2:]),
            (*args[:3], "2", *args[4:]),
            (*args[:5], "base:a/head:c"),
        ):
            self.assertIn("not on the board", self.check("audit", *wrong))
        partial = record(None, 1, PLAN)["results"][0]
        partial["complete"] = False
        self.comments = [note(PLAN, "summary", partial)]
        self.assertIn("not on the board", self.check("audit", *args))

    def test_a_code_review_needs_the_gate_of_its_artifact(self):
        args = ("--stage", "ai-review", "--round", "1", "--artifact")
        artifact = f"base:a/head:{self.head}"
        self.assertEqual(self.check("review", *args, artifact), "ALLOWED")
        self.assertIn("gated head", self.check("review", *args, "base:a/head:b"))
        self.verdict("FAIL")
        self.assertIn("not PASS", self.check("review", *args, artifact))


if __name__ == "__main__":
    unittest.main()
