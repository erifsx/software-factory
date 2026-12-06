# AGENTS.md

Instructions for AI coding agents (Claude Code, Codex, opencode, Bob) and for
humans working in this repository. Keep this file short: it is a table of
contents, not a manual.

## Purpose

This repository is factory-enabled. Work arrives as GitHub issues, gets a spec
and a plan, and is implemented on a branch by an agent or a person. Every
change lands through a pull request that passes `make verify` and human review.
A guardrail "frame" protects the files that define what "passing" means.

## Commands

- `make verify` is the verify contract: lint, typecheck, unit tests and
  end-to-end tests. Run it before you claim any work is done. CI runs exactly
  the same command.
- `factory frame check` checks your changes against the frame, banned text and
  JSON pins. The git hooks and the Claude Code hooks run it for you.
- Install `factory` with
  `go install github.com/erifsx/software-factory/cmd/factory@latest`. The hooks
  need it on PATH; without it they fail, and CI still enforces the frame.

## Layout

- `AGENTS.md`: this file. `CLAUDE.md` imports it.
- `Makefile`: the `verify` target.
- `.factory/`: factory configuration (`config.yaml`), signing keys
  (`allowed_signers`), banned text (`banned-text.json`), JSON pins
  (`json-pins.json`) and secret references (`env.tpl`).
- `.github/`: CODEOWNERS (with the frame), CI workflows, PR and issue templates.
- `.githooks/`: git hooks. `factory init` points `core.hooksPath` here.
- `.claude/settings.json`: Claude Code hooks.
- `docs/superpowers/specs/` and `docs/superpowers/plans/`: specs and plans.
- `docs/factory/`: factory runbooks, such as `break-glass.md`.

## Rules

- Write the test first, watch it fail, then make it pass.
- Run `make verify` and read its output before you say anything is done.
- Never skip, disable or weaken a test, a lint rule or a type check to get a
  green build. Banned text (for example `eslint-disable`, `@ts-ignore`,
  `t.Skip(`) is rejected on added lines.
- Never bypass git hooks.
- Keep changes small and focused on the issue you are working on.
- Never commit secrets. `.factory/env.tpl` holds `op://` references only.

## The frame

The frame is the block in `.github/CODEOWNERS` between `# factory:frame-begin`
and `# factory:frame-end`. It lists the files that define the rules: this file,
the Makefile, CI workflows, hooks, `.factory/` and the lint, typecheck and test
configuration.

- If a check fails, fix the code, not the rule.
- Never edit frame files to make a check pass.
- Frame changes need an owner's signature (`factory frame ratify`) before
  merge. A pull request that touches the frame without one stays red.
- If you believe a rule is wrong, say so in your report or the pull request.
  Do not change it yourself.

## Running under the factory

When `FACTORY_RUN=1` is set, you are running headless under the factory:

- Skip brainstorming: the spec is already approved on GitHub.
- Never ask questions. If you are blocked, write the blocker to
  `.factory-run/blocked.md` and stop.
- Use writing-plans, then executing-plans or subagent-driven-development.
- Use test-driven development and verification-before-completion throughout.
- Stay inside the task. Do not touch frame files.

When `FACTORY_RUN` is unset, a person is driving: normal interactive rules
apply.

## Specs and plans

- Specs live in `docs/superpowers/specs/`.
- Plans live in `docs/superpowers/plans/`.
- Name files `YYYY-MM-DD-<topic>.md`.
- A plan implements a spec. If the spec and the code disagree, raise it in the
  pull request rather than silently diverging.

<!-- Dogfood check: this line is a signed frame change. -->
