---
name: create-pipeline
description: Use when someone describes an outreach or go-to-market goal in their own words and wants it built with gtme — a list to work, people to find or qualify, notes to write, a campaign or CRM to fill — before any pipeline file exists.
---

# Create a pipeline

The human knows their goal, not gtme. You translate. They hear plain
words and see receipts; they never hear "enrich", "role", or "terminus"
unless they ask.

**Preflight.** `gtme version` (else `brew install gtme-run/tap/gtme`).
`gtme init` if `~/.gtme` is missing. First machine ever: "See it run" in
`https://gtme.run/start.md` first.

## 1. Talk first

A few turns, plain questions, until you can play the plan back. Skip
what the first message already answered.

- Who are you trying to reach, and where does the list come from today?
  (a file, a tool like Apollo, a group from an earlier run)
- What makes one of them worth your time? What rules someone out?
- What do you want to happen to the good ones? (a campaign, a CRM row, a
  spreadsheet, a list to look at first)
- What do you want to say, and what would you need to know about someone
  to say it?
- Which tools and accounts do you have? (the vendor names; never the keys)
- Roughly how many, how often, and what is one person worth getting right?

## 2. Play it back

One paragraph in their words: source, the keep rule, what gets looked
up, what gets written, where it lands, what a first run costs, what a
re-run costs. Get a yes before building.

## 3. Options, when there are options

If the answers admit more than one honest shape, give two or three, one
line each, in their words, with the cost and the trade: what it knows
about each person, what it spends, whether a human reads before it sends.
Recommend one and say why. If there is only one sensible shape, say so
and move on.

Shapes to draw from, each a runnable bundle in the repo's `bundles/`
(read its README; copy its `pipeline.yaml` out as the start):
qualify → group → send; email waterfall; the account shape; events via
CSV + cron; posts to engagers. `gtme help --agent` has every built-in
adapter's contract and four example pipelines. Every vendor adapter
(Apollo, Harvest, Attio, HubSpot, Instantly) is a registry entry: `gtme
adapters search <vendor>` finds one, and `gtme adapters add <id> <id>`
installs several at once, each verified first. Instantly takes its
campaign by id, never by name.

## 4. Build one step at a time

Start from the nearest bundle's `pipeline.yaml` or from the source alone.
Add one step. `gtme plan pipeline.yaml`. Fix what it names. Next step.
Each plan error is then about one thing.

```sh
gtme plan pipeline.yaml
```

Rules of thumb the plan will not tell you:

- The logic is YAML and SQL. Adapters fetch and send; every keep rule,
  score, rollup and pick is a `sql/filter` or `sql/transform` step, so
  the file alone says why a record passed. A model step writes answers as
  fields, and SQL decides on them. With `typesafe/ask`, one step asks
  every question about a record. (gtme.run/docs/patterns)
- Judge the record the question is about. To qualify a company by its
  people: traverse to the people, answer on person records, `sql/traverse`
  back over `works_at`, roll up with `sql/transform`, decide with
  `sql/filter`. Never keep people as a list on the company.
- One pipeline is one stage, ending on the type that stage is about:
  qualify accounts in one, find contacts in the next, through a group.
- Need a vendor call the registry lacks? A 1:1 endpoint is a binding for
  the registry (`/gtme:create-adapter`), not code in the campaign folder.
- Gate paid steps behind a filter: judge on what the source already
  shows, pay to look up only the ones that passed.
- Deliver last, keyed on email (`idempotency: email`), and `on_missing:
  skip` so nobody is sent without the fields the copy needs.
- A judgment's `uses:` is what the model sees. Say so when you change it.
- The text on any participant step is `template:` — a string or `{file:
  path}`. An `ai/*` template sees `config.*` only (records arrive as the
  payload); a `text/compose`, `human/*` or `agent/*` template also reads
  `record.<field>` for its `uses:` fields. Render the deterministic half
  of personalisation with `text/compose` (one field, no model, no cost)
  and spend the model on judgment. The shape, with the dialect's three
  moves — a conditional, a capped loop, a default:

  ```yaml
    - id: note
      use: text/compose
      uses: [first_name, welcome.segment, welcome.hooks]   # welcome.* came from an earlier step's provides:
      provides: [note]
      with:
        product: gtme                                     # any with: key the template reads is config.<key>
        template: |
          {%- if record.welcome.segment == "engineer" -%}
          {{ record.first_name | default: "Hi there" }} — {{ config.product }} has a CLI.
          {%- else -%}
          {{ record.first_name | default: "Hi there" }}, see{% for h in record.welcome.hooks limit:2 %} {{ h }}{% endfor %}.
          {%- endif -%}
  ```

  Tags: `if`/`elsif`/`else`/`unless`/`case`, `for` with `limit`. Filters:
  `default`, `truncate`, `size`, `first`, `last`, `join`, `upcase`,
  `downcase`, `capitalize`, `strip`, `date`. Nothing else; plan names
  anything outside the dialect or outside `uses:`. `template: {file:
  persona.md}` loads the text from beside the pipeline — the full example
  is `persona-file-and-text-compose` in `gtme help --agent`.
- A model step needs `ANTHROPIC_API_KEY` armed even though plan lists it
  as optional. Say which keys the human will set, by name only.

## 5. Hand off

When plan is clean, or fails only on `missing credential` (exit 3) for
keys the human will set: name those keys, then "Built. Next is a
rehearsal that spends nothing." Then `/gtme:run-pipeline`, which owns
simulate, dry-run, the arm gate, and the re-run.

## Do not

- Ask the human to read or write YAML. Show plans and receipts.
- Build the whole pipeline before the first `gtme plan`.
- Pick a shape for them when two would honestly do; recommend, then let them choose.
- Write a process adapter to filter, score, walk a list, or pick: that is SQL in the pipeline.
