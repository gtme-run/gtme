---
name: AI answers, SQL decides
description: A model step writes its answers as fields, and the thresholds and knock-outs live in the SQL step that reads them, so a new cut-off runs no model
for: "You're writing a pipeline where a model judges records, and you expect to tune the cut-off or combine several of its answers into one decision."
learn:
  - "how to split a judgment into answer fields and a `sql/filter` that decides"
  - "why changing a threshold in SQL re-runs no model and costs nothing"
  - "why an engine that writes every answer to one field gets every question in one step"
  - "when `ai/filter` on its own is the right step"
order: 2
roles: [builder, agent]
links:
  - to: /patterns/pipeline-decides
    type: depends-on
    description: The parent rule; this page applies it to model steps, which answer while the pipeline decides
  - to: /decisions#adr-069
    type: decided-by
    description: Pattern 2 of the five pipeline patterns, AI steps answer and SQL decides
  - to: /decisions#adr-039
    type: decided-by
    description: The judgment cache, whose signature covers the prompt and output shape and never the SQL after it
  - to: /decisions#adr-033
    type: decided-by
    description: AI steps declare their output fields, which is what lets a model write typed answers
  - to: /concepts/steps-and-roles
    type: relates-to
    description: The compose, filter, and review roles, and the review-then-filter step this pattern generalizes
  - to: /concepts/ledger
    type: relates-to
    description: Answers land as rows in current_values, which the deciding query reads
  - to: /concepts/adapter-tiers
    type: relates-to
    description: What a binding is, and why a registry binding such as typesafe/ask caches by its fields
  - to: /concepts/facts
    type: relates-to
    description: The cache window a binding's answers stay current for
  - to: /guides/iterate
    type: relates-to
    description: Editing a pipeline that has run, where a sql/filter change takes effect at once for $0
  - to: /patterns/roll-up-in-sql
    type: relates-to
    description: The next pattern, which rolls per-person answers up to a company in SQL
---

# AI answers, SQL decides

**A model [step](/concepts/pipeline) writes its answers as fields, and the thresholds and knock-outs live in the `sql/filter` that reads them.** Changing a cut-off is then a SQL edit that runs no model and costs nothing.

## The pipeline

**`ask` writes three answers about each person, and `decide` turns them into a verdict.** This page needs no key and spends $0.

`ask` runs on gtme's scripted test engine, which calls no model and replays answers from a file you write. The spec calls it test-only. A real run sets a model key (`ANTHROPIC_API_KEY`) and pays for each judgment on the first run only. [Simulate](/concepts/gate-ladder) uses the same engine but keeps nothing, and this page needs the [ledger](/concepts/ledger) to remember the first run.

Make a folder with its own ledger and four people:

```sh
mkdir -p qualify && cd qualify
export GTME_LEDGER=./ledger.db
cat > leads.csv <<'EOF'
Full Name,Email,Title,Company Website
Jane Doe,jane.doe@acme.com,VP Marketing,acme.com
Bob Stone,bob@globex.com,Head of Growth,globex.com
Carol Reyes,carol@initech.dev,Marketing Operations Manager,initech.dev
Dana Park,dana@umbrella.co,Account Executive,umbrella.co
EOF
```

Save this as `qualify.yaml`:

```yaml
name: qualify
version: 1

source:
  use: csv/source
  with:
    path: leads.csv
    columns: { full_name: Full Name, email: Email, title: Title, company_domain: Company Website }

steps:
  - id: ask
    use: ai/compose
    uses: [title, company_domain]
    provides:
      fit: { type: integer }
      owns_budget: { enum: ["yes", "no", "unclear"] }
      evidence: { type: boolean }
    with:
      template: >
        Answer three questions about this person.
        fit: from 0 to 100, how likely are they to buy outbound tooling?
        owns_budget: do they own the budget for it?
        evidence: do the title and domain give specific evidence for both answers?

  - id: decide
    use: sql/filter
    with:
      query: >
        SELECT identity_id FROM current_values
        WHERE field = 'qualify.fit' AND value >= 70
        INTERSECT
        SELECT identity_id FROM current_values
        WHERE field = 'qualify.owns_budget' AND value = 'yes'
        INTERSECT
        SELECT identity_id FROM current_values
        WHERE field = 'qualify.evidence' AND value = true

  - id: out
    use: csv/deliver
    with:
      path: out.csv
    variables:
      full_name: full_name
      fit: qualify.fit
    idempotency: email
```

Save the scripted answers as `answers.json`. The file is a list of model replies, and this one reply answers for all four people:

```json
["[{\"identity_key\":\"jane.doe@acme.com\",\"qualify.fit\":82,\"qualify.owns_budget\":\"yes\",\"qualify.evidence\":true},{\"identity_key\":\"bob@globex.com\",\"qualify.fit\":64,\"qualify.owns_budget\":\"yes\",\"qualify.evidence\":true},{\"identity_key\":\"carol@initech.dev\",\"qualify.fit\":71,\"qualify.owns_budget\":\"unclear\",\"qualify.evidence\":true},{\"identity_key\":\"dana@umbrella.co\",\"qualify.fit\":35,\"qualify.owns_budget\":\"no\",\"qualify.evidence\":false}]"]
```

Point the scripted engine at it:

```sh
export GTME_AI_ENGINE=fixture GTME_AI_FIXTURE=./answers.json
```

Run it:

```sh
gtme run qualify.yaml
```

The output ends with this [receipt](/concepts/runs-and-receipts):

```
step    adapter      in  out  empty  cached  filtered  failed  cost  avoided
source  csv/source   0   4    -      0       -         -       $0    -
ask     ai/compose   4   4    -      0       -         -       $0    -
decide  sql/filter   4   1    -      0       3         -       $0    -
out     csv/deliver  1   1    -      0       -         -       $0    -
total: $0 (estimated) spent
```

Jane passes. Bob owns the budget and scores 64, under the cut. Carol scores 71 with an `unclear` budget, and Dana fails all three conditions. The answers are stored as fields under the pipeline's name, such as `qualify.fit`, so `gtme query` can read any of them.

Now lower the cut-off. In `decide`, change `value >= 70` to `value >= 60`, and run again:

```sh
gtme run qualify.yaml
```

```
step    adapter      in  out  empty  cached  filtered  failed  cost  avoided
source  csv/source   0   4    -      0       -         -       $0    -
ask     ai/compose   4   0    -      4       -         -       $0    ?
decide  sql/filter   4   2    -      0       2         -       $0    -
out     csv/deliver  2   1    -      0       -         -       $0    -
out: 1 already delivered
total: $0 spent, $0.0000+? avoided via cache (4 records skipped)
```

`ask` asked nobody: all 4 are `cached`. `decide` re-read the stored answers and passed Bob, and `out` wrote him to `out.csv` and skipped Jane, who was already there. Both runs cost $0 here because the answers were scripted, and `avoided` reads `?` because the scripted engine has no price. With a real model the first run pays for four judgments and the second pays for none.

## One step asks every question

**When an engine writes every answer into one field, ask every question in one step.** The registry [binding](/concepts/adapter-tiers) `typesafe/ask` sends a record and a set of questions to TypeSafe's Jev model and writes all the answers to one field, `typesafe.answers`, keyed by question name. A `noul` question gets back a probability from 0 to 1 that the answer is yes. A binding caches by its fields, so a second `typesafe/ask` step on the same record finds `typesafe.answers` current and is skipped unless it has `as:`. Here's the step, which needs `TYPESAFE_API_KEY`, and the filter that reads it:

```yaml
  - id: ask
    use: typesafe/ask
    with:
      questions:
        buyer: { type: noul, instructions: "Would this person buy outbound tooling?" }
        owns_budget: { type: noul, instructions: "Does this person own the budget for outbound tooling?" }
        ev__buyer: { type: noul, instructions: "Is there specific evidence in the state that answers buyer?" }

  - id: decide
    use: sql/filter
    with:
      query: |
        SELECT identity_id FROM current_values
        WHERE field = 'typesafe.answers'
          AND json_extract(value, '$.buyer.noul') >= 0.7
          AND json_extract(value, '$.owns_budget.noul') >= 0.5
          AND json_extract(value, '$.ev__buyer.noul') >= 0.8
```

The step before it builds `typesafe.state`, the JSON the questions are about, with a `sql/transform`. The evidence check is one more question in the same set.

Ask every question of every record, even one whose answer the SQL may ignore. "Only ask about budget if the fit is high" is a decision, and it belongs in the filter. Jev bills input tokens only, $0.042 per million, so a question adds its own words to each call and nothing for the answer. Adding one later costs more: the binding treats `typesafe.answers` as current for its 30-day [cache window](/concepts/facts) whatever the questions were, so you'd set `cache: 0d` and ask every record again. An `ai/*` step behaves the same way for a different reason: a new field in `provides:` changes its judgment signature, and every record is judged again.

A second ask is right when its questions depend on what earlier steps found. Give it `as: { typesafe.answers: detail.answers }` to keep its answers and cache separate ([ADR-070](/decisions#adr-070)).

## The shape it replaces

**The cut-off goes in the prompt.** The same judgment as one `ai/filter`:

```yaml
  - id: fit
    use: ai/filter
    uses: [title, company_domain]
    with:
      template: >
        Keep people who score 70 or more out of 100 as likely buyers of
        outbound tooling, own the budget for it, and whose title and domain
        give specific evidence for both.
```

Run it, change 70 to 60, and run it again. With a scripted verdict for each person, the second run's step line reads:

```
fit: 4 in, 1 out, 0 cached, 3 filtered, 0 failed
```

Nothing is cached. The prompt changed, so every record is judged again, and with a model, paid for again. The next reader sees a verdict and a reason per person, and no score. They can't ask how many people sat between 60 and 70, or which condition knocked Carol out, without another paid run.

`ai/filter` is the right step for a single yes-or-no judgment, such as "does this person own outbound tooling decisions?" It writes a pass or fail verdict with a reason, and it can declare fields beside it. This pattern applies when a decision combines several answers, or has a threshold you'll want to tune.

## Why it's this way

**A model's answer costs money and SQL is free, so the part you'll change goes in SQL.** The decision record [ADR-069](/decisions#adr-069) makes this the second of five patterns, under the rule that [adapters fetch, the pipeline decides](/patterns/pipeline-decides). The judgment cache ([ADR-039](/decisions#adr-039)) keys an AI step's reuse on its adapter, model, prompt, and output shape, and the SQL after it is in none of those. Declared fields ([ADR-033](/decisions#adr-033)) are what let the model write typed answers for SQL to read.

What it gives up: every record pays for every question, including the ones a knock-out drops. And the model never sees the cut-off, so it can't lean a borderline case toward the line.

## Where it shows up

- [Steps and roles](/concepts/steps-and-roles) gates an `ai/review` grade with a `sql/filter` that keeps A and B, the same split for a label.
- [Iterate](/guides/iterate) shows a `sql/filter` edit taking effect on the next run for $0.
- [Judge each record and roll up in SQL](/patterns/roll-up-in-sql) takes per-person answers like these up to a company.
