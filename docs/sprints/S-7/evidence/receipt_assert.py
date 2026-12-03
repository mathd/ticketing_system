#!/usr/bin/env python3
"""Assert the TKT-492 supplement and v1 receipt facts that the S-7 report states. Prints each check and ends with PASS or FAIL; exit 0 only on PASS. Read only."""
import glob, hashlib, json, os, subprocess, sys

ROOT = sys.argv[1]  # checkout at the candidate
EV = os.path.join(ROOT, "docs/evidence/TKT-492")
SUP = os.path.join(EV, "runs/supplement-2026-12-03")
FIELDS = ["offline_control", "transport", "error_classification", "status", "decision"]
NOTICE = "Synced 2 offline scan(s) — 1 conflict flagged for the operator."
V1 = {
    "baseline-01/run-20260927T234917112Z-9db69da7": {
        "samples.jsonl": "1427f4a21ec01eea37f338a09773546d82eb6176ec0b80f1573be3a54fbfcf21",
        "warmups.jsonl": "6af1d5306b7017b19eec339e67e138721bab54c87196cde0387c2bbb896d71fe",
        "health.jsonl": "5b2b4ec4b8d408145b8b449aa149a70eeed433d290f1d3c8316bc370b7ee9d86",
        "fixtures.json": "7f7bd8b1a5aba5d5ceca441986a897f46ce3144f8548443f52e4099687740754",
        "correctness.json": "910bc79065dd0f13bcf7844aca25fc683dda238cd618ed527b6d701bea09e478",
        "metadata.json": "c09c62a5aeafcbe9deab8f858c272d1b927e84bae2521b43378b57528d1da351",
    },
    "baseline-02/run-20260928T000044752Z-f83a75d0": {
        "samples.jsonl": "4093ac1015e0ec88408d6c75a1f4e1d14afaa75cc7e8f01008fafaf77fcbbf9d",
        "warmups.jsonl": "0821aa07d32074977980404417a6e80c0ac0e45a9481bf749e4f8962cad7ea3f",
        "health.jsonl": "c6f4612e056fc5f6abc865dd051e346ee855f1b1143a73f478f4f6e06a19f7dd",
        "fixtures.json": "7f7bd8b1a5aba5d5ceca441986a897f46ce3144f8548443f52e4099687740754",
        "correctness.json": "f0d6a6e0b689c7fc43ebb6b455641d676d3c2e724a7e913fffb2fdf905857b25",
        "metadata.json": "ca57d2f028ba6e37a255ff153b429ac0bc0e6fd599d435acbb55302b4519ab02",
    },
}
failures = []


def check(name, ok, detail=""):
    print(("ok   " if ok else "FAIL ") + name + (f" ({detail})" if detail else ""))
    if not ok:
        failures.append(name)


def sha(p):
    return hashlib.sha256(open(p, "rb").read()).hexdigest()


def jsonl(p):
    return [json.loads(l) for l in open(p) if l.strip()]


head = subprocess.run(["git", "-C", ROOT, "rev-parse", "HEAD"], capture_output=True, text=True).stdout.strip()
print("checkout HEAD", head)
rec = json.load(open(os.path.join(EV, "verification/supplement-2026-12-03.json")))
harness = {"runner": "run.mjs", "analyzer": "analyze.mjs", "offline_evidence": "offline-evidence.mjs"}
for k, f in harness.items():
    check(f"harness {f} equals receipt", sha(os.path.join(EV, f)) == rec["harness_sha256"][k])

runs = sorted(glob.glob(os.path.join(SUP, "run-*")))
check("seven supplement runs", len(runs) == 7, str(len(runs)))
rows = 0
for r in runs:
    n = os.path.basename(r)
    v = json.load(open(os.path.join(r, "verdict.json")))
    check(f"{n} committed verdict trusted pass", v["trusted"] is True and v["result"] == "pass")
    m = json.load(open(os.path.join(r, "metadata.json")))
    check(f"{n} metadata harness equals receipt", m["harness_sha256"] == rec["harness_sha256"])
    caps = {(x["fixture_alias"], x["occurrence_id"]): x for x in jsonl(os.path.join(r, "captures.jsonl"))}
    samp = {(x["fixture_alias"], x["occurrence_id"]): x for x in jsonl(os.path.join(r, "samples.jsonl"))}
    check(f"{n} captures and samples share keys", set(caps) == set(samp), f"{len(caps)} rows")
    bad = [k for k in caps if k in samp and any(caps[k].get(f) != samp[k].get(f) for f in FIELDS)]
    check(f"{n} observed fields equal", not bad, f"{len(bad)} mismatches")
    rows += len(caps)
    s = json.load(open(os.path.join(r, "correctness.json")))["supplement"]
    no = s["operator_notice"]
    check(f"{n} notice exact, visible, one node, absent before reconnect",
          no["text"] == NOTICE and no["expected_text"] == NOTICE and no["visible"] is True
          and no["status_node_count"] == 1 and no["pre_reconnect_present"] is False)
    pa = s["pre_a_check"]
    check(f"{n} B committed before any A request",
          pa["b_committed_event"]["id"] == pa["expected_b_occurrence_id"] and pa["a_request_count"] == 0 and pa["a_response_count"] == 0)
check("35 joined rows", rows == 35, str(rows))

for mut in rec["live_mutations"]["results"]:
    codes = {c["code"] for c in mut["correctness_failures"]} | {c.get("code") for c in mut.get("capture_mismatches", []) if isinstance(c, dict)}
    check(f"live mutation {mut['mutant']} analyzer exit 1, restored hashes",
          mut["analyzer_exit"] == 1 and mut["restored_harness_sha256"] == rec["harness_sha256"]
          and (mut["expected_failure"].split()[0].rstrip(",") in codes | {mut["verdict_result"]}),
          f"{mut['verdict_result']}, expected {mut['expected_failure']}")
check("eight live mutations", len(rec["live_mutations"]["results"]) == 8)

for run, files in V1.items():
    d = os.path.join(EV, "runs", run)
    meta = json.load(open(os.path.join(d, "metadata.json")))
    for f, h in files.items():
        check(f"v1 {run.split('/')[0]} {f} sha256", sha(os.path.join(d, f)) == h)
        if f != "metadata.json":
            check(f"v1 {run.split('/')[0]} {f} equals metadata.evidence_sha256", meta["evidence_sha256"].get(f) == h)

print("PASS" if not failures else f"FAIL {len(failures)}")
sys.exit(0 if not failures else 1)
