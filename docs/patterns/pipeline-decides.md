---
name: Adapters fetch, the pipeline decides
description: An adapter gets data from a vendor or sends to one, and every filter, score, and pick is a SQL step in the pipeline file
for: "You're about to put a threshold, a score, or a top-N pick into an adapter's code, or you're reading a pipeline and can't tell from the YAML why a record passed."
learn:
  - "which job belongs to an adapter and which belongs to a SQL step"
  - "how a score and a threshold read as sql/transform and sql/filter"
  - "what changing a threshold costs when the decision lives in SQL"
  - "when a process adapter is still the right call"
order: 1
roles: [builder, extender, agent]
links:
  - to: /concepts/adapter-tiers
    type: depends-on
    description: What bindings and process adapters are, and the test between the two tiers
  - to: /concepts/steps-and-roles
    type: depends-on
    description: sql/transform works in the enrich role and sql/filter in the filter role, like any other step
  - to: /concepts/pipeline
    type: relates-to
    description: The file this pattern keeps readable
  - to: /concepts/facts
    type: relates-to
    description: A SQL step's facts carry the hash of the query that wrote them
  - to: /concepts/gate-ladder
    type: relates-to
    description: Plan prints each SQL step's reads and writes before anything runs
  - to: /concepts/campaign-is-a-folder
    type: relates-to
    description: A bundle is the campaign folder the email-waterfall example ships as
  - to: /guides/iterate
    type: relates-to
    description: Changing a pipeline that has already run, which a threshold edit is
  - to: /guides/interrogate
    type: relates-to
    description: Asking the ledger why one record has the value it has
  - to: /guides/process-adapter
    type: relates-to
    description: Writing a process adapter for a call a binding can't make
  - to: /guides/bundles
    type: relates-to
    description: The bundles that follow this pattern, packaged to rerun
  - to: /patterns/ai-answers-sql-decides
    type: relates-to
    description: The same rule for model steps, whose answers are fields a SQL step reads
  - to: /patterns/roll-up-in-sql
    type: relates-to
    description: The same rule across records, where a company is decided by its people
  - to: /patterns/one-endpoint-one-binding
    type: relates-to
    description: Where a vendor call goes after the decisions come out of it
  - to: /decisions#adr-069
    type: decided-by
    description: The five pipeline patterns, this one first
  - to: /spec#10a-the-binding-tier--universal-steps--decided-adr-022027
    type: decided-by
    description: How sql/transform and sql/filter run, and when a binding graduates to a process adapter
---

# Adapters fetch, the pipeline decides

**[Adapters](/concepts/adapter-tiers) fetch and send, and every decision about a record is a SQL step in the [pipeline](/concepts/pipeline) file.** An adapter gets data from a vendor or sends to one. Filters, scores, rollups, picks, and knock-outs are `sql/filter` and `sql/transform` steps, so the YAML and its queries are enough to tell why a record passed.

## The pipeline

Here's a pipeline that scores four people and keeps the ones worth contacting. The fetch is `demo/enrich`, the binary's built-in enrichment, which calls no vendor and charges a pretend $0.01 per record so the [receipt](/concepts/runs-and-receipts) has real arithmetic. The last step writes a local `out.csv`. So this spends only pretend money and sends nothing past your disk.

```yaml
name: qualify
version: 1

source:
  use: csv/source
  with:
    path: contacts.csv
    columns: { full_name: Full Name, email: Email, title: Title, company_domain: Company Website }

steps:
  - id: enrich                  # the get: one vendor call per record, no decision
    use: demo/enrich
    with:
      cost_per_record_usd: 0.01

  - id: points                  # the score, in SQL you can read
    use: sql/transform
    with:
      uses: [demo.score, title]
      provides: [qualify.points]
      query: >
        SELECT s.identity_id,
               CAST(s.value AS INTEGER)
                 + CASE WHEN t.value LIKE 'VP%' OR t.value LIKE 'Head of%' THEN 20 ELSE 0 END
                 AS "qualify.points"
        FROM current_values s
        LEFT JOIN current_values t ON t.identity_id = s.identity_id AND t.field = 'title'
        WHERE s.field = 'demo.score'

  - id: keep                    # the decision: one threshold, in one place
    use: sql/filter
    with:
      uses: [qualify.points]
      query: >
        SELECT identity_id FROM current_values
        WHERE field = 'qualify.points' AND CAST(value AS INTEGER) >= 90

  - id: out                     # the send: a local file
    use: csv/deliver
    with:
      path: out.csv
    variables:
      points: qualify.points
    idempotency: email
```

```sh
gtme run qualify.yaml
```

The output is similar to the following:

```
run 01MA067ZFMNBGHD8BB1DG9H05X — done
step    adapter        in  out  empty  cached  filtered  failed  cost     avoided
source  csv/source     0   4    -      0       -         -       $0       -
enrich  demo/enrich    4   4    -      0       -         -       $0.0400  -
points  sql/transform  4   4    -      0       -         -       $0       -
keep    sql/filter     4   2    -      0       2         -       $0       -
out     csv/deliver    2   2    -      0       -         -       $0       -
total: $0.0400 (estimated) spent
```

Each job sits in its own [step](/concepts/steps-and-roles). The `enrich` step fetched a `demo.score` for each person and decided nothing. The `points` step added 20 for a VP or Head of title and wrote `qualify.points` as a [fact](/concepts/facts). The `keep` step kept 2 of 4 at 90 or more. Here's every score, from [the ledger](/concepts/ledger):

```sh
gtme query "SELECT i.identity_key, v.value AS points FROM current_values v
            JOIN identities i ON i.id = v.identity_id
            WHERE v.field = 'qualify.points' ORDER BY points DESC" --format table
```

The output is the following:

```
identity_key       points
jane.doe@acme.com  120
dev@umbrella.co    101
bob@globex.io      89
carol@initech.dev  69
4 rows
```

Bob missed by one point. To let him through, change `90` to `85` in the `keep` query and run the file again. The output is similar to the following:

```
run 01MA0685D8HY6JVN61EC7QZ9HZ — done
step    adapter        in  out  empty  cached  filtered  failed  cost  avoided
source  csv/source     0   4    -      0       -         -       $0    -
enrich  demo/enrich    4   0    -      4       -         -       $0    $0.0400
points  sql/transform  4   4    -      0       -         -       $0    -
keep    sql/filter     4   3    -      0       1         -       $0    -
out     csv/deliver    3   1    -      0       -         -       $0    -
out: 2 already delivered
total: $0 spent, $0.0400 avoided via cache (4 records skipped)
```

The fetch came from the cache, the SQL steps ran again (they never cache), and `out` wrote Bob's row alone. The threshold was one number in the file, and the rerun cost $0. `gtme show bob@globex.io --provenance` names the score's source as `sql/transform @ b2779ce25beb`, the hash of the query that computed it.

## The shape it replaces

**The same job in one process adapter puts the reasons inside a program.** A [process adapter](/guides/process-adapter) is a script that speaks gtme's wire protocol. Here's the pipeline when one does all of it:

```yaml
steps:
  - id: qualify
    use: qualify-contacts       # a process adapter: fetches, scores, and drops
    with:
      top: 25
```

Its script calls the vendor, adds 20 for a VP title, drops anyone under 90, and keeps the best 25. The receipt still counts what passed, and [`gtme plan`](/concepts/gate-ladder) still shows the step's fields. Neither says why Bob failed. To find out, the next reader opens the script. To move the threshold, someone edits the script and ships a new version of the adapter.

The pipeline shows the order of steps and hides the reasons. An operator or an agent can't change a decision in the script by editing YAML, and can't check one with `gtme query` afterward.

## Why

**SQL is where the decisions are readable, so it's where they go.** The decision record [ADR-069](/decisions#adr-069) made this the first of five pipeline patterns. A `sql/transform` reads current values and writes fields. A `sql/filter` reads them and writes a pass or a fail. Both run offline at no cost and print their reads and writes in the plan ([SPEC §10a](/spec#10a-the-binding-tier--universal-steps--decided-adr-022027)).

A process adapter is still right for a call a binding can't make, such as OAuth or several round trips per record, and it returns what it fetched. The tier test is unchanged: a binding, an adapter written as YAML, becomes a process adapter when the vendor call itself needs logic, such as a signed request. Logic about whether a record passes goes in SQL whichever tier fetched it.

**What it gives up.** SQL is a smaller language than Python, and a score with many terms is a long query. A pipeline also grows a step for each decision, so the file gets longer while each step gets plainer. And gtme doesn't enforce the rule. The runner can't read a script for its decisions, so the pattern holds through review and through the skills an agent follows.

## Where it shows up

- The `email-waterfall` [bundle](/concepts/campaign-is-a-folder) runs two email finders and a verifier, with a `sql/filter` after each fetch that decides who goes on. [Package and share a campaign](/guides/bundles) covers running a bundle.
- [AI answers, SQL decides](/patterns/ai-answers-sql-decides) applies the rule to model steps, and [Judge each record and roll up in SQL](/patterns/roll-up-in-sql) applies it across records.
- [One endpoint, one binding](/patterns/one-endpoint-one-binding) is where a vendor call goes after the decisions come out of it.
- [Iterate](/guides/iterate) is the full procedure for changing a pipeline that has run, and [Interrogate](/guides/interrogate) shows why one record has the value it has.
