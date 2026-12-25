"""Refuse a pipeline step that starts before its evidence exists.

Run it before each review call, audit call, council round, move to Building,
push and merge. It reads the board records, the gate verdict and the pull
request. It writes nothing except one receipt line in the ledger file.
See references/reviews.md § Step checks.

Commands:
    review | audit | council | building | push | merge
              print ALLOWED (exit 0) or REFUSED: <reason> (exit 1)
    report    count the early steps, the missing receipts and the STOP waits

It cannot see a step that nobody checked or recorded, and it cannot prove who
wrote an owner answer. `report` compares the board with the ledger, so a
recorded step with no receipt is counted.
"""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

sys.path.insert(0, str(Path(__file__).resolve().parent))
from review_round import (  # noqa: E402
    MAX_REVIEW_ROUNDS,
    load,
    require,
    review_action,
    text,
    validate_policy,
)

MAX_COUNCIL_ROUNDS = 3
STAGES = ("plan-review", "ai-review", "sprint-review")
STEPS = ("review", "audit", "council", "building", "push", "merge")
FENCED = re.compile(r"^```json\n(.*?)\n```", re.M | re.S)
GUIDE = re.compile(r"<!-- sdlc:stage=ai-review kind=review-guide -->")
ORDER = ("STOP", "FIX", "REVIEW_AGAIN", "HUMAN_REVIEW")


def blocks(comment: dict[str, Any]) -> list[dict[str, Any]]:
    """Return the JSON objects in the fenced blocks of one comment."""
    found = []
    for match in FENCED.finditer(comment.get("body", "")):
        try:
            value = json.loads(match.group(1))
        except ValueError:
            continue
        if isinstance(value, dict):
            found.append(value)
    return found


def entry(comment: dict[str, Any], key: str, stage: str) -> dict[str, Any] | None:
    """Return the object under `key` that names this review stage."""
    for block in blocks(comment):
        value = block.get(key)
        if isinstance(value, dict) and value.get("stage") == stage:
            return value
    return None


def moment(value: Any) -> datetime:
    require(text(value), "a stop and an owner answer need a time")
    parsed = datetime.fromisoformat(value)
    require(parsed.tzinfo is not None, "a stop or answer time needs a time zone")
    return parsed


def identity(record: dict[str, Any]) -> tuple[Any, ...]:
    return record.get("round"), record.get("area"), record.get("arm")


def round_records(comments: list[Any], stage: str) -> list[tuple[int, dict[str, Any]]]:
    """Return the latest contract record of each round, area and arm, with its index.

    A review comment with no readable record is refused: it could hide a STOP.
    """
    latest = {}
    for index, comment in enumerate(comments):
        if comment.get("kind") != "review" or comment.get("stage") != stage:
            continue
        if entry(comment, "council", stage):
            continue
        record = next((b for b in blocks(comment) if "results" in b), None)
        require(
            record is not None,
            f"{stage} review comment {index} has no readable round or council record",
        )
        latest[identity(record)] = (index, record)
    return sorted(latest.values(), key=lambda item: item[0])


def council_rounds(comments: list[Any], stage: str) -> int:
    numbers = [
        value.get("round")
        for comment in comments
        if comment.get("kind") == "review"
        and (value := entry(comment, "council", stage))
    ]
    require(all(type(n) is int for n in numbers), "a council record needs its round")
    return max(numbers, default=0)


def owner_answers(comments: list[Any], stage: str) -> list[tuple[int, dict[str, Any]]]:
    """Return the valid owner answers of one stage, with their index."""
    found = []
    for index, comment in enumerate(comments):
        value = entry(comment, "ownerAnswer", stage)
        if comment.get("kind") != "decision" or value is None:
            continue
        require(
            text(value.get("owner"))
            and text(value.get("answer"))
            and isinstance(value.get("allows"), list),
            f"owner answer in comment {index} needs owner, answer and allows",
        )
        moment(value.get("at"))
        found.append((index, value))
    return found


def limit(answers: list[tuple[int, dict[str, Any]]], key: str, default: int) -> int:
    values = [value.get(key, default) for _, value in answers]
    require(all(type(n) is int for n in values), f"{key} must be an integer")
    return max([default, *values])


def last_result(
    comments: list[Any],
    stage: str,
    policy: dict[str, Any],
    before: int | None = None,
) -> tuple[str, int, int] | None:
    """Return the contract output, round and index of the last completed round."""
    records = [
        item
        for item in round_records(comments, stage)
        if before is None or item[1]["round"] < before
    ]
    if not records:
        return None
    number = max(record["round"] for _, record in records)
    # A later securityPass setting must not invalidate an older record.
    policy = {**policy, "securityPass": {"enabled": False}}
    outputs = []
    for index, record in records:
        if record["round"] == number:
            known = owner_answers(comments[:index], stage)
            allowed = limit(known, "reviewThrough", MAX_REVIEW_ROUNDS)
            output = review_action(record, policy, max(allowed, number))
            outputs.append((ORDER.index(output), -index))
    rank, index = min(outputs)
    return ORDER[rank], number, -index


def check_stop(
    comments: list[Any],
    stage: str,
    step: str,
    policy: dict[str, Any],
    before: int | None = None,
) -> None:
    """Refuse a step after a STOP until its blocker and an owner answer exist."""
    last = last_result(comments, stage, policy, before)
    if last is None:
        return
    output, number, index = last
    if output != "STOP":
        require(
            output == "HUMAN_REVIEW" or step in {"review", "council"},
            f"{stage} round {number} returned {output}, not HUMAN_REVIEW",
        )
        return
    blocker = next(
        (
            (position, value)
            for position, comment in enumerate(comments)
            if position > index
            and comment.get("kind") == "blocker"
            and (value := entry(comment, "stop", stage))
            and value.get("round") == number
        ),
        None,
    )
    require(blocker, f"{stage} round {number} returned STOP and has no blocker record")
    position, stop = blocker
    answers = [
        value for place, value in owner_answers(comments, stage) if place > position
    ]
    require(answers, f"{stage} round {number} returned STOP and has no owner answer")
    require(
        all(moment(value["at"]) >= moment(stop.get("at")) for value in answers),
        "the owner answer is older than the STOP",
    )
    require(
        any(step in value["allows"] for value in answers),
        f"the owner answer to the {stage} STOP does not allow {step}",
    )


def check_review(
    comments: list[Any],
    stage: str,
    number: int,
    policy: dict[str, Any],
    area: str | None = None,
) -> None:
    records = [record for _, record in round_records(comments, stage)]
    following = max((r["round"] for r in records), default=0) + 1
    # The four sprint areas share a round, so an area can still join the current one.
    current = {r.get("area") for r in records if r["round"] == following - 1}
    if records and number == following - 1 and area not in current:
        following = number
    require(number == following, f"the next {stage} round is {following}, not {number}")
    allowed = limit(
        owner_answers(comments, stage), "reviewThrough", MAX_REVIEW_ROUNDS
    )
    require(number <= allowed, f"{stage} is authorized through round {allowed}")
    check_stop(comments, stage, "review", policy, number)


def check_council(
    comments: list[Any], stage: str, number: int, policy: dict[str, Any]
) -> None:
    done = council_rounds(comments, stage)
    require(
        number == done + 1,
        f"the next council round is {done + 1}, not {number}; post each council record",
    )
    allowed = limit(
        owner_answers(comments, stage), "councilThrough", MAX_COUNCIL_ROUNDS
    )
    require(number <= allowed, f"the council of {stage} is limited to round {allowed}")
    check_stop(comments, stage, "council", policy)


def initial_posted(
    comments: list[Any], stage: str, number: int, artifact: str, area: str | None
) -> bool:
    """Return whether the complete initial result of this lens pair is on the board."""
    return any(
        block.get("lens") == "initial"
        and block.get("complete") is True
        and block.get("stage") == stage
        and block.get("round") == number
        and block.get("artifact") == artifact
        and block.get("area") == area
        for comment in comments
        for block in blocks(comment)
    )


def run(*command: str, cwd: str | Path, ok: bool = True) -> str:
    done = subprocess.run(
        command, cwd=cwd, capture_output=True, text=True, check=False
    )
    require(
        done.returncode == 0 or not ok,
        f"{' '.join(command[:3])} failed: {done.stderr.strip()}",
    )
    return done.stdout.strip()


def check_gate(root: Path, verdict_path: str) -> str:
    """Read the gate verdict and return HEAD when it is a PASS for this exact tree."""
    head = run("git", "rev-parse", "HEAD", cwd=root)
    require(not (root / ".gate.lock").exists(), "the gate is still running")
    require(
        not run("git", "status", "--porcelain", cwd=root), "the tree is not committed"
    )
    path = root / verdict_path
    verdict = path.read_text(encoding="utf-8").strip() if path.exists() else "missing"
    fields = dict(re.findall(r"(\w+)=(\S+)", verdict))
    require(verdict.startswith("PASS "), f"the gate verdict is not PASS: {verdict}")
    require(fields.get("head") == head, f"the gate verdict is not for {head}: {verdict}")
    digest = run(str(root / "scripts/gate.sh"), "--digest", cwd=root)
    require(fields.get("tree") == digest, "the gate verdict is for another tree")
    return head


def check_pull_request(root: Path, number: int, head: str) -> None:
    view = json.loads(
        run("gh", "pr", "view", str(number), "--json", "headRefOid,comments", cwd=root)
    )
    require(
        view["headRefOid"] == head,
        f"the pull request head is {view['headRefOid']}, not {head}",
    )
    require(
        any(GUIDE.search(comment["body"]) for comment in view["comments"]),
        "the review guide is not on the pull request",
    )
    # gh exits nonzero for a failed or pending check, but still prints the list.
    output = run(
        "gh", "pr", "checks", str(number), "--required", "--json", "name,bucket",
        cwd=root, ok=False,
    )  # fmt: skip
    checks = json.loads(output or "[]")
    require(checks, "the pull request shows no required hosted check")
    waiting = [c["name"] for c in checks if c["bucket"] != "pass"]
    require(not waiting, f"required hosted checks have not passed: {', '.join(waiting)}")


def recorded_steps(comments: list[Any], policy: dict[str, Any]) -> dict[str, Any]:
    """Replay the board records in order and check each step against what came before."""
    steps, early, missing = [], [], []
    building = False

    def add(step: str, stage: str, number: Any, area: Any, check: Any) -> None:
        name = [step, stage, number, area]
        if name in steps:
            return
        steps.append(name)
        try:
            check()
        except ValueError as exc:
            early.append({"step": name, "reason": str(exc)})

    for index, comment in enumerate(comments):
        earlier, stage = comments[:index], comment.get("stage")
        if stage == "coding" and not building:
            building = True
            add(
                "building", "plan-review", None, None,
                lambda: check_stop(earlier, "plan-review", "building", policy),
            )  # fmt: skip
        if stage not in STAGES:
            continue
        building = building and stage != "plan-review"
        council = entry(comment, "council", stage)
        if council and comment.get("kind") == "review":
            number = council.get("round")
            add(
                "council", stage, number, None,
                lambda: check_council(earlier, stage, number, policy),
            )  # fmt: skip
            continue
        for block in blocks(comment):
            number, area = block.get("round"), block.get("area")
            record = comment.get("kind") == "review" and "results" in block
            if not record and block.get("lens") != "initial":
                continue
            again = ["audit", stage, number, area] in steps
            add(
                "review", stage, number, area,
                lambda: check_review(earlier, stage, number, policy, area),
            )  # fmt: skip
            if record and not again:
                steps.append(["audit", stage, number, area])
                if not initial_posted(
                    earlier, stage, number, block.get("artifact"), area
                ):
                    missing.append(["audit", stage, number, area])
    return {"steps": steps, "early": early, "initialNotPosted": missing}


def stop_waits(comments: list[Any]) -> list[dict[str, Any]]:
    """Return the time from each recorded STOP to the first owner answer."""
    waits = []
    for index, comment in enumerate(comments):
        for stage in STAGES:
            stop = entry(comment, "stop", stage)
            if comment.get("kind") != "blocker" or stop is None:
                continue
            answer = next(
                (v for i, v in owner_answers(comments, stage) if i > index), None
            )
            seconds = answer and int(
                (moment(answer["at"]) - moment(stop.get("at"))).total_seconds()
            )
            waits.append(
                {"stage": stage, "round": stop.get("round"), "seconds": seconds}
            )
    return waits


def report(
    notes: list[dict[str, Any]], ledger: list[dict[str, Any]], policy: dict[str, Any]
) -> dict[str, Any]:
    result: dict[str, Any] = {"notes": {}}
    for note in notes:
        comments = note.get("comments", [])
        found = recorded_steps(comments, policy)
        lines = [line for line in ledger if line["key"] == note["key"]]
        allowed = [
            [line["step"], line["stage"], line["round"], line["area"]]
            for line in lines
            if line["result"] == "ALLOWED"
        ]
        expected = list(found.pop("steps"))
        if (note.get("pr") or {}).get("state") == "merged":
            expected += [["push", None, None, None], ["merge", "ai-review", None, None]]
        result["notes"][note["key"]] = {
            **found,
            "refused": [line for line in lines if line["result"] == "REFUSED"],
            "missingReceipts": [step for step in expected if step not in allowed],
            "stopToAnswer": stop_waits(comments),
        }
    for name in ("early", "initialNotPosted", "refused", "missingReceipts"):
        result[name] = sum(len(item[name]) for item in result["notes"].values())
    return result


def fetch(key: str, board: str, vault: str) -> dict[str, Any]:
    """Read one ticket (TKT-n) or sprint note (S-n) from the board."""
    kind = "sprint" if key.startswith("S-") else "ticket"
    query = urllib.parse.urlencode({"key": key, "vault": vault})
    with urllib.request.urlopen(f"{board}/{kind}?{query}", timeout=30) as reply:
        note = json.load(reply)[kind]
    require(note["key"] == key, f"the board returned another note than {key}")
    return note


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("step", choices=(*STEPS, "report"))
    parser.add_argument("keys", nargs="+", help="ticket or sprint key")
    parser.add_argument("--ledger", required=True, help="JSON lines file of receipts")
    parser.add_argument("--config", default=".claude/sdlc.config.json")
    parser.add_argument("--stage", choices=STAGES, help="review, audit and council")
    parser.add_argument("--round", type=int, help="review, audit and council")
    parser.add_argument("--area", help="sprint-review only")
    parser.add_argument("--artifact", help="review and audit: the frozen artifact")
    parser.add_argument("--pr", type=int, help="merge: the pull request number")
    parser.add_argument("--root", default=".", help="the worktree of the ticket")
    parser.add_argument("--board", default="http://localhost:8787")
    args = parser.parse_args()
    ledger, root, step = Path(args.ledger), Path(args.root).resolve(), args.step
    stage = {"building": "plan-review", "merge": "ai-review"}.get(step, args.stage)
    head = None
    try:
        config = load(args.config)
        policy = validate_policy(config)
        notes = [
            fetch(key, args.board, config["sprints"]["vault"]) for key in args.keys
        ]
        if step == "report":
            lines = ledger.read_text(encoding="utf-8") if ledger.exists() else ""
            receipts = [json.loads(line) for line in lines.splitlines()]
            print(json.dumps(report(notes, receipts, policy), indent=1))
            return 0
        require(len(notes) == 1, "check one key at a time")
        comments = notes[0].get("comments", [])
        verdict = config["code"]["gateVerdict"]
        if step in {"review", "audit", "council"}:
            require(stage and args.round, f"{step} needs --stage and --round")
        if step in {"review", "audit"}:
            require(args.artifact, f"{step} needs --artifact")
            require(
                (stage == "sprint-review") == bool(args.area),
                "--area is required for sprint-review only",
            )
        if step == "review":
            check_review(comments, stage, args.round, policy, args.area)
            if stage == "ai-review":
                head = check_gate(root, verdict)
                require(
                    args.artifact.endswith(f"/head:{head}"),
                    f"the review artifact is not for the gated head {head}",
                )
        elif step == "audit":
            require(
                initial_posted(comments, stage, args.round, args.artifact, args.area),
                f"the initial result of {stage} round {args.round} is not on the board",
            )
        elif step == "council":
            check_council(comments, stage, args.round, policy)
        elif step == "building":
            check_stop(comments, stage, step, policy)
        else:
            if step == "merge":
                require(args.pr, "merge needs --pr")
                check_stop(comments, stage, step, policy)
            head = check_gate(root, verdict)
            if step == "merge":
                check_pull_request(root, args.pr, head)
        result, reason = "ALLOWED", None
    except (ValueError, KeyError, TypeError, AttributeError, OSError) as exc:
        result, reason = "REFUSED", str(exc) or type(exc).__name__
        if step == "report":
            print(f"FAIL: {reason}")
            return 1
    receipt = {
        "at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
        "key": args.keys[0],
        "step": step,
        "stage": stage,
        "round": args.round,
        "area": args.area,
        "head": head,
        "result": result,
        "reason": reason,
    }
    ledger.parent.mkdir(parents=True, exist_ok=True)
    with ledger.open("a", encoding="utf-8") as stream:
        stream.write(json.dumps(receipt) + "\n")
    print(result if reason is None else f"{result}: {reason}")
    return 0 if result == "ALLOWED" else 1


if __name__ == "__main__":
    raise SystemExit(main())
