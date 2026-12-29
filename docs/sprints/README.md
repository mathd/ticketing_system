# Sprint records

These are committed snapshots. The board owns current sprint and ticket state. An approval in a
start brief applies only to its named scope and targets; a report does not grant a new approval.

| Sprint | Records |
|---|---|
| S-2 | [Preparation](S-2/preparation.md), [start prompt](S-2/start-prompt.md), [HTML report](S-2/report.en.html), [report data](S-2/report.en.json), [publication evidence](S-2/evidence/TKT-563/publication/README.md) |
| S-3 | Clear scanner outcomes and reliable sync · [HTML report](S-3/report.en.html), [report data](S-3/report.en.json) |
| S-4 | Refunds and exchanges reach one final state · [HTML report](S-4/report.en.html), [report data](S-4/report.en.json) |
| S-5 | The storefront states the real checkout outcome · [HTML report](S-5/report.en.html), [report data](S-5/report.en.json) |
| S-6 | Finish started reliability work · [HTML report](S-6/report.en.html), [report data](S-6/report.en.json) |
| S-7 | Reservation retry and scanner latency evidence · [HTML report](S-7/report.en.html), [report data](S-7/report.en.json) |
| S-8 | The buyer can retry the same selection after any hold end · [HTML report](S-8/report.en.html), [report data](S-8/report.en.json) |
| S-9 | The storefront hold matches the server hold · [HTML report](S-9/report.en.html), [report data](S-9/report.en.json) |
| S-10 | Safe seated reservation retries after refund or expiry · [HTML report](S-10/report.en.html), [report data](S-10/report.en.json) |
| S-11 | Checkout outcomes and capacity stay truthful · [HTML report](S-11/report.en.html), [report data](S-11/report.en.json) |
| S-12 | A refused payment ends its order, and Commerce trusts only direct, complete peer answers · [HTML report](S-12/report.en.html), [report data](S-12/report.en.json) |

## Raw evidence

The reports and the summaries are here. The logs, samples and receipts are in the release
[evidence-2026-12-29](https://github.com/mathd/ticketing_system/releases/tag/evidence-2026-12-29), one archive for each sprint, and
one for [TKT-492](../evidence/TKT-492/README.md). S-3 and S-4 have none. A file that a record links to also stays here. To get an archive and check it:

```sh
gh release download evidence-2026-12-29 -R mathd/ticketing_system -D /tmp/evidence
(cd /tmp/evidence && sha256sum -c "$OLDPWD/docs/sprints/evidence.sha256")
tar xzf /tmp/evidence/S-12-evidence.tar.gz -C /tmp/evidence
```

Without the release, commit `7ba95e98` has the same files at the same paths: `git show 7ba95e98:<path>`. A path in a
report is a path at the commit that the report names.

The S-2 report records functional delivery and technical readiness at its candidate, with owner
closure pending in that snapshot. Do not interpret the preparation's "planned" or the report's
"active" as today's status. Read the recorded baseline, scope digest, candidate, and receipts.
The documentation evaluation did not re-run or visually inspect these historical artifacts.
