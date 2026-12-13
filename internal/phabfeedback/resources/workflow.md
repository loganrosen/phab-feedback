# Phabricator feedback

Use the CLI for all deterministic operations. Do not reimplement its HTTP
requests or expose tokens and cookies in commands or output.

## Select a runner

Use an installed `phab-feedback` first. Otherwise use `go run` without
installing an executable. Stop with a clear installation error if neither
runner exists; do not install tools on the user's behalf.

```bash
if command -v phab-feedback >/dev/null 2>&1; then
  PHAB_FEEDBACK=(phab-feedback)
elif command -v go >/dev/null 2>&1; then
  PHAB_FEEDBACK=(go run github.com/loganrosen/phab-feedback/cmd/phab-feedback@latest)
else
  printf '%s\n' 'phab-feedback requires phab-feedback or go on PATH' >&2
  exit 1
fi
```

Run every example below through `"${PHAB_FEEDBACK[@]}"`.

## Inspect before acting

Use `list` to discover work and the revision-first overview to assess it:

```bash
"${PHAB_FEEDBACK[@]}" list --role reviewing --format json
"${PHAB_FEEDBACK[@]}" D123 --format json
```

Run `D123 --threads=all --format json` for grouped conversations or
`D123 --timeline --format json` for the complete chronology before classifying
feedback or choosing a mutation. The CLI defaults to human-readable text, so
agents should request JSON whenever they need fields or IDs. Take comment IDs
only from their `id` fields. Never infer them from ordering, URLs, transaction
IDs, or diff IDs. Treat `orphan_replies` as ungrouped; do not guess their parent.

## Require approval per mutation

Immediately before each mutation, obtain approval for the exact revision,
comment IDs, message text, action, and whether it drafts or publishes. Treat
draft creation and submission as separate mutations requiring separate
approval. Prefer message files or stdin:

```bash
"${PHAB_FEEDBACK[@]}" D123 comment --message-file reply.txt
"${PHAB_FEEDBACK[@]}" D123 reply 456 --message-file - < reply.txt
```

- Treat `comment` as an immediate top-level post.
- Treat `remove-comment` as an immediate removal after type validation.
- Treat `reply` and `done` as draft creation.
- Treat `request-review` and `plan-changes` as immediate author status
  mutations, separate from replies, Done, and publication approval.
- Run `D123 submit` only after separate approval to publish all pending drafts.
- Before any submission, warn that Phabricator publishes every eligible pending
  inline draft owned by the current user on that revision, including unrelated
  drafts created earlier in the browser or by another command.
- Do not override Phabricator submission warnings. Treat every dialog,
  including `Empty Comment` and `Action(s) With No Effect`, as blocked
  publication. Surface the bounded dialog response to the user. When an inline
  is still being edited, have the user save or close that editor, re-inspect
  pending drafts, and approve a retry.
- Use `D123 reply ... --submit` only when combined creation and publication
  were explicitly approved.
- Use `D123 reply ... --done` only when the reply and Done action were both
  explicitly approved. Add `--submit` only when publication was also approved.
  For a parent's first reply, `--done` requires `--submit` and publishes twice,
  reply first, because Phabricator drops a Done state published with a first
  reply. If publication is not approved yet, draft only the reply now and mark
  Done after it is published.
- Use `D123 done ... --submit` only when drafting the Done states and publishing
  all pending drafts were both explicitly approved.
- Use `remove-comment` only for an accidental top-level comment.

Never combine reply, Done, removal, submission, or status actions implicitly.
If a `done` command is interrupted, inspect the comment and rerun `done` before
any later submission; the upstream toggle may have left a pending undo-Done
draft without returning a result.

## Hand the revision back to reviewers

After addressing feedback on an authored revision in Needs Revision, offer
Request Review to return it to reviewers. Do not perform it merely because the
user approved replies or publication: obtain approval for the exact revision
and status action. Plan Changes removes a revision from review queues while
the author prepares changes and also requires separate approval.

Use standalone actions when publication is not requested:

```bash
"${PHAB_FEEDBACK[@]}" D123 request-review --format json
"${PHAB_FEEDBACK[@]}" D123 plan-changes --format json
```

These actions take effect immediately through Conduit and do not publish any
pending inline drafts. Only the author may use them. Request Review is allowed
from Needs Revision, Changes Planned, Accepted, or Draft; Plan Changes is
allowed from Needs Review, Needs Revision, Accepted, or Draft. No-op, closed,
unknown, and non-author transitions fail before mutation. Reviewer decisions
are out of scope.

With approval for publication and the status action, use either mutually
exclusive flag on `submit` or `reply --submit`:

```bash
"${PHAB_FEEDBACK[@]}" D123 submit --request-review --format json
"${PHAB_FEEDBACK[@]}" D123 reply 456 --message-file reply.txt \
  --submit --request-review --format json
```

Combined commands require matching browser and Conduit-token accounts; an
unidentifiable or mismatched browser viewer blocks the command before drafting
or publishing. Plain `submit` still needs only a browser session.
Hosts without notification-server and Conpherence initialization may omit
viewer metadata entirely. Combined status flags are unavailable there; use
separately approved standalone status actions instead.
Publication runs first and remains revision-wide for the browser user. The
status change runs afterward through Conduit, so notifications may be separate.
The author and status are rechecked immediately before that transaction.

Every publication dialog or failed reply/Done stage blocks the status change.
For first-reply Done, both submissions and the Done check must succeed first;
approval must cover reply, Done, both submissions, and the status action.
If there are no drafts to publish, use the standalone action rather than
overriding an Empty Comment dialog. Status flags are not supported on
`done` or `batch`; inspect their results before requesting a standalone action.

Inspect `status_action` in combined results (or the standalone result), not
just the publication flag. `verified` means the edit was accepted and the
expected status was observed. `accepted-unverified` means the edit was accepted
but the resulting status was not confirmed. `unknown` remains uncertain even
when a read observes the target status; it does not prove this transaction
caused the change. `blocked`, `rejected`, and `not-attempted` are not success.

For `accepted-unverified` or `unknown`, run `verify --status` before considering
another mutation. If the expected status is visible, do not repeat the action.
After partial success, inspect the revision and pending drafts, then obtain
fresh approval for only the unfinished standalone operation. Never blindly
rerun a combined reply/Done/publication command: earlier stages may already
have taken effect. The CLI never automatically retries a status mutation.

Use `D123 verify --status needs-review --format json` to observe the handoff
status, alone or combined with reply/Done expectations. A status mismatch exits
nonzero and reports expected and observed values under `revision_status`.

## Batch approved actions

For several approved inline actions on one revision, write a JSON manifest with
the exact revision, comment IDs, reply text, and optional `done: true` values:

```json
{
  "revision": "D123",
  "actions": [
    {"comment_id": 456, "reply": "Updated as requested.", "done": true},
    {"comment_id": 457, "done": true}
  ]
}
```

Validate it before acting:

```bash
"${PHAB_FEEDBACK[@]}" batch actions.json --dry-run --format json
```

Run without `--submit` to create drafts only. Add `--submit` only when
publication of all pending drafts was explicitly approved. The CLI validates
the complete manifest and all target comments before mutation, creates drafts
in order, and reports unavoidable remote partial failures.

If an action gives a comment its first reply and `done: true`, the dry run
reports `two_phase: true` with `--submit` and fails without it. Phabricator
drops a Done state published together with a first reply, so `--submit` drafts
and publishes every reply, then drafts and publishes the Done states. Tell the
user that approval covers two submissions. Without approval to publish, split
the work: a reply-only batch, then after its approved submission, a Done-only
batch.

Each submission is revision-wide for the current user, not scoped to the
manifest. If all requested Done states are already published and the batch
creates no new draft, the CLI reports `outcome: "not-attempted"` so it does not
publish unrelated drafts; use the standalone `submit` command only after
separate approval if those existing drafts should be published.
Treat `outcome: "blocked"` as a failed pre-request prerequisite, not a benign
skip; fix the reported credential or CSRF problem before asking to retry.
`outcome: "not-attempted"` can also follow an earlier reply or Done failure;
check the command exit status and `recovery` before treating it as benign.

## Isolate Mozilla-only actions

Treat `rate --helpful`, `rate --unhelpful`, and `ai-review` as Mozilla Review
Helper actions. Ratings and AI review requests take effect immediately. Request
AI review only after the relevant changes are published and the user selected
that reviewer.

## Verify reply linkage and visible Done state

After submission, use `verify` with each expected reply-parent pair and Done
state:

```bash
"${PHAB_FEEDBACK[@]}" D123 verify \
  --reply 901:456 \
  --done 456 \
  --format json
```

The command exits nonzero if a visible reply is missing, the direct parent does
not match, or Conduit reports a requested comment as not Done. It does not
independently prove reply publication. Upstream Conduit also reports
`isDone=true` for both published Done and a pending undo-Done draft, so treat
Done verification status `observed` and the per-comment
`done-or-pending-undo` state as visible-state checks, not definitive
publication proof. Inspect the revision before submission when pending state
matters. Do not mark the parent Done without separate approval.
