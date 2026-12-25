# Cross-story retrospective

Read the closeout of every member ticket except the closure task, whose closeout comes after the
release (the `kind=metrics` comment with its `learnings:` and `retro:` sections), the review findings, the material decisions and the human's later steering. Group
the repeated causes, the late discoveries, the duplicated work, the tests and reviews that cost too
much, and the controls that caught or missed real defects. Name the stories and the observations that
support each pattern. One agent's view of its own task does not show a problem for the whole project.

Read the board's data too: `GET /metrics?sprint=` for the counts and for the time per member. A member
with `attributed: null` has unknown time. Do not read it as zero. A sprint with `historyGaps` has
unreliable history and metrics. Say so in the retrospective.

For a defect class that review found in more than one story (the `defect-classes:` sections of the
closeouts, the `bugClass` and `priorFinding` fields of the review records), propose a control at the
source: a regression test, a lint rule, a review-guidance entry or a skill change. Cite the
occurrences and say which control would prevent the next one. Repetition alone does not prove that a
lint rule fits.

Run `step_check.py report` on every member and on the sprint key (`sdlc-ticket/references/reviews.md`
§ Step checks). Report its totals and the time from each STOP to the owner answer in `measurements`.

Report review convergence in `measurements`, per stage (`plan-review`, `ai-review`): rounds to pass,
and finding dispositions (fixed, noted, rejected, deferred), counted once per finding across lenses and
rounds through `priorFinding`. Say what the counts cannot show: `rejected` does not separate a wrong
finding from an intentional choice, and `deferred` does not mean the finding did not matter. Also
report the share of findings below the repeat threshold that were fixed: a share near 100% means that
the cost test did not run. Missing history is unknown, not zero.

For each useful candidate, state:

- the evidence,
- the consequence,
- the expected benefit,
- the destination,
- the proposed action: adopt, reject, trial or no action.

Keep a local choice in the story's records. Join related decisions into one ADR candidate only when
they set a lasting constraint, touch several parts of the system or are costly to reverse. Do not make
an ADR for a routine name or a file mechanic. A shared decision that constrained dependent work
should have been reviewed when it was made. Show a late discovery as a process observation.

Propose short changes to a skill or to the process, with their trade-offs and an idea to evaluate
them. Keep the incident details in the retrospective. An agent's suggestion is evidence. It is not
authority to change a rule, a permission or the gates of this sprint. The human selects the
improvements. A selected change becomes reviewed follow-up work. Finishing future improvements is not
a release condition.

## What you return

Return the shared result for the area `retrospective`. Set `stage` to `sprint-review` and `area` to
`retrospective` on the record and on both lens results. Show the candidates apart from the human's
actual selections. "No repeated pattern" and "no worthwhile change" are valid results when the
inspected records support them. Do not invent a lesson to fill the report.
