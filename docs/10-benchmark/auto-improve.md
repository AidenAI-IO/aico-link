---
sidebar_position: 5
---

# Benchmark Auto-Improve

> Status: disabled until configured. The analysis has run on the self-hosted
> runner and filed a real issue during pre-merge trials; the follow-up comment on
> an open issue in a new window is covered by tests. The pipeline never edits code.

Auto-improve analyzes completed daily benchmark runs and reports the defects it
can support with evidence as GitHub issues. A developer fixes each issue locally,
typically with a coding agent; the issue is written to be that agent's starting
point. Nothing is changed in the repository automatically.

Auto-improve uses recorded daily evidence and current source code first.
It reruns a task only to resolve a specific question. Every published finding
passes mechanical checks and an independent audit. By default, each run files
at most three new issues.

```mermaid
flowchart TD
    A["Odd-day trigger"] --> B["Collect pending daily runs"]
    B --> C["Diagnosis (read-only model)"]
    C --> D["Evidence checks"]
    D --> E{"What evidence is needed?"}
    E -->|"daily evidence sufficient"| H["Independent batch audit"]
    E -->|"specific question"| F["Rerun one representative task"]
    E -->|"cannot verify"| G["Record insufficient evidence"]
    F -->|"usable evidence"| H
    F -->|"inconclusive"| G
    H --> I["Deduplicate against issues; cap new issues"]
    I --> J["Publisher rechecks and files or comments"]
```

## Pipeline

1. **Discovery.** The workflow runs at 01:37 UTC on odd calendar days and
   collects every pending scheduled `Benchmark` run on `main` completed between
   three hours and 13 days ago. Older runs are no longer eligible. If more than 13
   runs are pending, discovery stops with an error instead of dropping evidence;
   dispatch with `source_run` subsets to process them before they age out. Each task keeps its outcome per daily run. A
   run that failed before any task ran (its artifact holds only the dashboard)
   stays in the window as an empty source. Discovery also loads the repository's
   existing auto-improve issues and how people resolved them.
   Before grouping attempts, the driver excludes daily results with status
   `judge_error` and records the excluded count per run in `manifest.json`.
   Other attempts of the same task stay in the window. A tool reporting a
   judge error during a failed task still counts as a failure. Each task's
   failure ratio uses only days with at least one retained attempt.
2. **Diagnosis.** A read-only session scans the task index in `input.json`
   before investigating likely causes. It compares outcomes across days,
   failed assertions, rubric verdicts, judge notes, replies and ordered tool
   calls. Fields listed in `detail_only` are available in full in the linked
   task detail. The reviewer checks the original evidence, relevant screenshots
   and source code before grouping tasks that share one root cause. Each finding has a domain:
   - `agent`: agent Go code, prompts, tool descriptions or skills;
   - `benchmark`: evaluation defects in the runner, task definitions, grading or
     environment, with an observable symptom such as a setup failure, judge error,
     environment failure, failed tool result, hard assertion or error text;
   - `external`: hardware, firmware, app or service code the runner cannot execute.

   The session sees earlier issues and is told not to re-propose findings people
   rejected. A cause that an open issue already tracks is proposed again with that
   issue's targets, so a confirmed finding can update that issue.
3. **Evidence checks.** Trusted code drops a finding that cites a task not
   observed failing in the window, cites no existing repository source file, or
   has no evidence. Agent findings must target agent-eligible failures that the
   diagnosis did not itself attribute to the evaluator or environment. Benchmark
   findings need a valid symptom. Every indexed task needs a screened finding,
   an evaluation or environment explanation citing its detail file, or a reason
   for insufficient evidence tied to that file. Unexpected keys in the initial
   diagnosis block the run. For missing tasks the driver starts one follow-up
   session if usage records show at least eight turns and 30 seconds remain. It stages only
   the missing tasks, with their own detail file numbers. The driver discards
   a follow-up that refers to tasks outside this set.

   Screened findings continue even if the follow-up fails or leaves gaps.
   `manifest.json` records coverage and the job summary lists any missing tasks.
   The artifact keeps the two responses in `diagnosis.json` and
   `diagnosis-followup.json`. A complete review can still produce zero issues.
4. **Deciding whether to rerun.** The default is `recheck.kind=none`.
   The reviewer looks for the first deviation in the original trace, compares
   successful and failed attempts, and checks the relevant source and task
   definition. A task status by itself cannot establish the cause. Benchmark
   findings need the stated symptom in the records. External code and device
   tasks that this runner cannot execute need evidence from at least two
   distinct daily runs.

   When a new attempt can answer a specific question, diagnosis supplies one
   representative target and the reason in `recheck`. Valid reasons are a gap
   in a trace (`incomplete_trace`), a relevant change (`changed_code`), possible
   intermittent behavior (`flakiness`) or competing explanations
   (`competing_causes`). The driver checks the target against the screened
   finding and the current task catalog. Only runnable `isolated` and
   `mobilegym` tasks qualify. If the evidence is inadequate and no useful
   check is available, the reviewer records `insufficient_evidence`.

   Only a requested rerun needs the benchmark credentials and a Docker image.
   The driver runs each selected task once per judging mode in a fresh daemon
   using the checked-out revision. Agent findings need an evaluable failure.
   Benchmark findings need the specified symptom and skip rejudging. A passing
   rerun can go to audit only for suspected flakiness with matching failures
   on that task in at least two daily runs. The issue discloses the pass.
5. **Independent audit.** A fresh read-only session reviews up to eight findings
   together. It shares a task index and source files across the batch. For
   each finding it checks the original evidence, current implementation, any
   requested rerun, and alternatives such as evaluator scope or setup errors.
   The response schema lists the allowed `finding_id` values for that batch.
   If the reviewer returns an exact task key instead, the driver can recover
   the ID only when the key belongs to one finding in the batch, appears in
   the verdict's targets, and all those targets belong to that finding.
   The original key remains in `audit-batch-N.json` and is recorded as
   `audit_task_key` in `manifest.json`. Only `confirmed` findings can become drafts.

   Detail file citations must cover exactly the final target subset.
   A requested rerun must remain in the subset and have a valid trace citation.
   Each draft needs a tracked code location and acceptance criteria. For
   citations with line ranges the link points to the first cited line.
   Missing or duplicate verdicts leave the window open. Other valid verdicts
   still proceed. The artifact records the decisions in `audit-batch-N.json`,
   and `manifest.json` identifies each finding's verification method, audit
   batch and requested reruns.
6. **Deduplication and limit.** Findings are identified by domain and target
   tasks, not by model wording. Against issues the pipeline filed earlier:
   - an open issue sharing a target receives one comment per window instead of a
     duplicate;
   - a closed issue that was closed as not planned or labeled `invalid`,
     `wontfix`, `duplicate` or `auto-improve:false-positive` suppresses findings
     whose targets it covers; they are not reproduced or refiled;
   - an issue closed as completed is linked from a new issue as a possible
     regression.

   Within one run, a finding that overlaps an earlier one is dropped. New issues
   are ranked by reproduced targets, failing daily runs and breadth, and at most
   `AUTO_IMPROVE_MAX_ISSUES` (default 3) are filed.
7. **Publication.** A separate job with only `issues: write` files the drafts
   from `issues.json`. It rechecks every draft against the repository's current
   issues first, so retries are idempotent and issues filed or closed since
   discovery are respected. When publication is enabled, confirmed drafts can
   be filed even if other tasks still need review.

Issue metadata is a hidden comment in the body. Only issues authored by the
workflow's bot (`github-actions[bot]`, or the login in
`AUTO_IMPROVE_ISSUE_AUTHOR`) are trusted for deduplication and suppression, so an
issue written by someone else cannot suppress or redirect findings.

## Issue content

Each issue is labeled `auto-improve`, its title starts with `[auto-improve][<domain>]`, and it contains:

- a header stating where the fix belongs (Go code, prompt, tool description,
  skill, benchmark code, task definition or external code), the agent models
  that failed, and whether the failure is model-dependent: the code or prompt
  already states the right behavior and the model does not follow it, so the
  maintainer decides whether to harden the code or accept it;
- a summary and the user-visible impact;
- a table of the affected tasks with their environment, how many daily runs
  failed, and whether the task reproduced on the branch and commit the analysis
  ran on (`main` for scheduled runs);
- the command that runs each task the way CI does (`--auto-agent-setup`, plus
  the case's execution mode and target platform), and a note when the task
  needs an environment bridge;
- expected and actual behavior, and the root cause;
- code locations as permalinks at the analyzed commit, so later edits do not
  shift the cited lines;
- evidence citations, links to the original daily runs and a link to the
  analysis artifacts (14-day retention). Each finding's `daily-observations.json`
  records the outcomes of its tasks across the window.
- acceptance criteria a fix must meet, and an optional, non-binding fix direction.

Model-written text is treated as untrusted: mentions are broken so they notify no
one, HTML comments are escaped so they cannot forge metadata, and fields are
length-limited. Structural parts such as metadata, the task table and commands
are generated by trusted code.

To reject a finding, close the issue as not planned, or add the
`auto-improve:false-positive` label and close it. An open issue is never treated as
rejected: later runs comment on it instead. Once closed, the pipeline will not file
those tasks again in that domain, and the next diagnosis sees the outcome.

## Running and testing

Entry points are [the workflow](../../.github/workflows/auto-improve.yml),
[the driver](../../benchmark/ci/auto_improve/driver.py), the
[issue renderer](../../benchmark/ci/auto_improve/issues.py) and the
[discovery and publisher](../../benchmark/ci/auto_improve/control.py).

The workflow runs only on `main`; other branches and pull requests never trigger it.

- **Manual run.** Dispatch it from `main`. Without `publish_issues=true` the run
  only analyzes: the artifact contains `issues.json` and the rendered
  `issues/*.md`, and nothing is written to GitHub. Issues are filed only with
  `publish_issues=true`:

  ```bash
  gh workflow run auto-improve.yml --ref main -f publish_issues=true
  ```

  Add `-f source_run=<id>[,<id>...]` to select specific completed daily runs.
- **Schedule.** Set `AUTO_IMPROVE_ENABLED=true`. Scheduled runs on `main` file
  issues.

If missing tasks are the only remaining problem, a run with drafts reports
`partial` and a run without drafts reports `blocked`. A failed reproduction
or audit session also reports `blocked`. Neither status marks the window processed. The next scheduled
run can pick up those daily runs again. Publication rechecks existing issues
and skips observations already filed for the same window.

Each run uploads its evidence as `auto-improve-<run>-<attempt>`. A separate
`auto-improve-source-<identity>` marker excludes the window's daily runs from
later discovery, and it is uploaded only once nothing is left to file: by the
publish job after every issue action succeeds, or directly when a settled run
(`completed` or `no_failures`) has no issue action. A run that errors, is
cancelled, could not execute a reproduction attempt, fails to publish, or only
analyzed (a manual run without `publish_issues=true`) uploads no marker, so the
next run analyzes the same window again.

## Configuration

| Name | Kind | Purpose |
| --- | --- | --- |
| `AUTO_IMPROVE_ENABLED` | Variable | Opt into scheduled execution; default disabled |
| `AUTO_IMPROVE_REVIEW_AGENT` | Variable | `opencode` (default), `chat-completions` or `claude-code` for both diagnosis and audit |
| `AUTO_IMPROVE_REVIEW_MODEL` | Variable | Model ID accepted by the selected gateway |
| `AUTO_IMPROVE_REVIEW_BASE_URL` | Variable | Required API base for OpenCode and Chat Completions, optional Anthropic Messages base for Claude Code |
| `AUTO_IMPROVE_REVIEW_API_KEY` | Secret | Review-model credential; supplied only to review sessions |
| `AUTO_IMPROVE_REVIEW_MAX_TURNS` | Variable | Turns for diagnosis including follow-up, and separately for each audit batch. Default 48, range 8–100 |
| `AUTO_IMPROVE_MAX_ISSUES` | Variable | New issues per run, default 3; comments on existing issues are not counted |
| `AUTO_IMPROVE_ISSUE_TOKEN` | Optional secret | Bot token for publication when organization policy requires it; otherwise the job's `GITHUB_TOKEN` is used |
| `AUTO_IMPROVE_ISSUE_AUTHOR` | Variable | Login of that bot token, so its issues are trusted for deduplication |
| `AUTO_IMPROVE_DELAY_HOURS` | Variable | Minimum age after a daily run completes; default 3 |

The workflow installs a pinned OpenCode CLI by default. Set the base to the
OpenAI-compatible API root (for example, `https://gateway.example/v1`). The
gateway must support streaming Chat Completions, native tool calls and image
input for screenshots. OpenCode uses the configured model ID unchanged and
the review key as a Bearer token. Each diagnosis and independent audit batch runs
in a fresh session with only `read`, `grep` and `glob` allowed inside the staged
workspace. OpenCode reserves two turns within the session budget. If an answer
fails JSON parsing or schema validation, it requests a corrected object in the
same session with tools disabled. Only truncation or a tool call allows a
second turn. An automatic continuation by the CLI counts as that turn.
The manifest records the finish reason for each formatting attempt. The driver
rejects incomplete answers, schema errors and changes to a valid audit verdict.
This also protects verdicts in JSON objects surrounded by prose. If those
objects contain conflicting verdicts for the same finding, the audit fails before formatting.

For gateways without native tool calls, select `chat-completions` to use the
built-in JSON reviewer. It uses the same API root and requires JSON object mode.

For an existing Anthropic Messages deployment, set `AUTO_IMPROVE_REVIEW_AGENT`
to `claude-code` before the next run. Only this option installs Claude Code.
The CLI receives the base without a trailing `/v1` as `ANTHROPIC_BASE_URL` and
the review key as `ANTHROPIC_API_KEY`.

The [Industry Analysis weekly report](../../.github/workflows/industry-analysis-weekly.yml)
shares the model, base URL and review key. With OpenCode selected, the report
still uses direct Chat Completions without tools. Use a manual preview with
`dry_run=true` to check the report without publishing it.

OpenCode and the built-in reviewer request non-thinking mode for DeepSeek.
The built-in reviewer retries a truncated turn once with a larger budget.
Industry Analysis requests a shorter report once. Neither workflow accepts
a truncated result.

All reviewers can read only staged evidence and source. They must return the
same validated result. Reproduction uses separate `BENCHMARK_AGENT_*` and
`BENCHMARK_JUDGE_*` credentials. Only the publisher can write issues.

The initial diagnosis and its optional follow-up share 48 turns by default
and one 15-minute deadline. Each audit batch gets its own budget. The driver has
two hours and the job has 150 minutes. There is no model-cost cap. The manifest
records token counts when available. Missing cost estimates appear as unavailable.

## Boundaries

- The pipeline reports defects; it does not fix them, open pull requests, or merge.
- One passing attempt cannot establish that an intermittent failure is fixed.
- Findings about ADB and external devices rely on repeated daily failures and audit.
- Findings outside the agent, the benchmark, and external device or service code
  are not filed.
