---
name: One endpoint, one binding
description: A vendor call that maps to one API endpoint is a registry binding that exposes every parameter and returns every field, and the pipeline decides
for: "You're about to wrap a vendor call for a pipeline, or you're reviewing a campaign folder that ships its own adapter, and want to know whether it belongs in the registry."
learn:
  - "when a vendor call is a binding in the registry and when it's a process adapter"
  - "what fully configurable with full output means for a binding's config and provides"
  - "why the filter on a vendor's answer goes in a SQL step, not in the adapter"
  - "what a campaign-folder adapter costs the next pipeline"
order: 4
roles: [extender, builder, agent]
links:
  - to: /patterns/pipeline-decides
    type: depends-on
    description: This pattern keeps the adapter to fetching so the pipeline can decide; that page shows the deciding half
  - to: /concepts/adapter-tiers
    type: depends-on
    description: The two tiers, the registry, and the rule for when a call outgrows a binding
  - to: /guides/add-a-binding
    type: relates-to
    description: How to write the binding this page recommends, with auth, pagination, and fixtures
  - to: /guides/publish-to-registry
    type: relates-to
    description: How a binding written for one campaign becomes a registry entry every pipeline can install
  - to: /guides/process-adapter
    type: relates-to
    description: The tier for a call a binding can't make, such as OAuth or several round trips per record
  - to: /start/add-a-vendor
    type: relates-to
    description: The first binding most people write, keyless and one page long
  - to: /concepts/gate-ladder
    type: relates-to
    description: Simulate runs the binding against its recorded responses, which is how the receipt on this page spent nothing
  - to: /reference/cli/adapters
    type: relates-to
    description: The search, add, verify, and update verbs that read and install registry entries
  - to: /reference/binding-manifest
    type: relates-to
    description: Every key of a binding.yaml, including config_schema and provides
  - to: /patterns/ai-answers-sql-decides
    type: relates-to
    description: The same split for model steps, where typesafe/ask passes questions through and SQL reads the answers
  - to: /decisions#adr-069
    type: decided-by
    description: The five pipeline patterns; this page is the fourth
  - to: /decisions#adr-059
    type: decided-by
    description: Every vendor adapter is a registry entry, and harvest/profile split into two one-call bindings
  - to: /decisions#adr-063
    type: decided-by
    description: A process adapter can be a registry entry too, verified and pinned by checksum
---

# One endpoint, one binding

**A vendor call that fits one API endpoint belongs in the registry as a [binding](/concepts/adapter-tiers).** It takes every documented parameter as config and returns every field a pipeline could use, and the [pipeline](/concepts/pipeline) decides in SQL.

## The pipeline

Say a campaign needs its emails verified before delivery. Look in the registry first, the public index of bindings anyone can install. Searching spends nothing:

```sh
gtme adapters search neverbounce
```

```
ID                  ROLE    TIER      INSTALL                               DESCRIPTION
neverbounce/verify  enrich  verified  gtme adapters add neverbounce/verify  Verify one email per record with NeverBounce's Single Check…
```

It's there, one binding for one endpoint. Installing it fetches the file from GitHub at a pinned commit, so it doesn't change until you run `gtme adapters update`. It also runs the binding's recorded responses offline, and spends nothing:

```sh
gtme adapters add neverbounce/verify
```

```
fetched github.com/gtme-run/gtme-bindings/neverbounce-verify@6866eb3ad4fd21f2b8c800a5a38ee90e4a3c28ab at 6866eb3ad4fd
neverbounce/verify v1 — enrich (person)
  calls:       api.neverbounce.com
  demands:     NEVERBOUNCE_API_KEY
  needs:       email* (* required)
  provides:    neverbounce.result, neverbounce.suggested_correction
  fixtures:    ok — 5 response(s) on file, 1 record(s) extracted
installed neverbounce/verify at /tmp/you/.gtme/adapters/neverbounce-verify — pinned to 6866eb3ad4fd
```

Here's the part of its `binding.yaml` that matters for this pattern, trimmed:

```yaml
# neverbounce/verify — email verifier, one NeverBounce Single Check per record.
# Run it AFTER the step that provides `email` (apollo/enrich) and BEFORE the
# deliver step, then gate with a sql/filter on `neverbounce.result`.
...
# result values: valid | invalid | disposable | catchall | unknown

provides:
  type: object
  additionalProperties: false
  properties:
    neverbounce.result: { type: string }
    neverbounce.suggested_correction: { type: string }
```

The binding writes NeverBounce's verdict for every record, whatever it is. The pipeline decides what counts as deliverable:

```yaml
steps:
  - id: verify                  # the registry binding: one call, every field it returns
    use: neverbounce/verify

  - id: deliverable             # the decision, in SQL
    use: sql/filter
    with:
      query: >
        SELECT identity_id FROM current_values
        WHERE field = 'neverbounce.result' AND value IN ('valid', 'catchall')

  - id: out
    use: csv/deliver
    with:
      path: out.csv
    variables:
      result: neverbounce.result
    idempotency: email
```

Run it with `--simulate`, which replays the binding's recorded responses instead of calling NeverBounce. It spends nothing, sends nothing, and writes nothing to [the ledger](/concepts/ledger):

```sh
gtme run verify.yaml --simulate
```

The output is similar to the following:

```
...
run 01MA08ZW7D2EM6F034TR9AKZTK — done (SIMULATED — recorded responses only; nothing sent, nothing persisted)
step         adapter             in  out  empty  cached  filtered  failed  cost     avoided
source       csv/source          0   3    -      0       -         -       $0       -
verify       neverbounce/verify  3   3    -      0       -         -       $0.0240  -
deliverable  sql/filter          3   1    -      0       2         -       $0       -
out          csv/deliver         1   0    -      0       -         -       $0       -
out: resolved variables for 1 record(s) — review, then run again without --dry-run to arm:
  jane.doe@acme.com
    result: "valid"
total: $0.0240 (estimated) spent
```

The `$0.0240` is the binding's estimate, $0.008 per check for three records. Under simulate, nothing was called. The [receipt](/concepts/runs-and-receipts) counts every drop on `deliverable`, the step whose SQL made it. To stop sending to catch-all addresses, take `'catchall'` out of that list.

That's it. The next pipeline that needs verified emails installs the same binding and writes its own filter.

## The shape it replaces

**The usual shortcut is an adapter in the campaign folder that calls one endpoint with a few parameters hard-coded.** It keeps the fields its first pipeline needed and drops the rest. Often it filters too, returning only the valid emails or only the profiles whose title matches. It works for that campaign. Then three things go wrong:

1. The next pipeline needs a parameter the first one hard-coded, or a field it dropped, so it writes a second adapter for the same endpoint.
2. A reader of the pipeline can't see why a record was dropped. The rule lives in the adapter's code, and the receipt counts the drop on a fetch step. [Adapters fetch, the pipeline decides](/patterns/pipeline-decides) covers this one.
3. Nobody else can install it. It isn't in the registry, so it has no pin, no fixture check, and no `gtme adapters search` hit.

## Why

**The decision record, [ADR-069](/decisions#adr-069), makes this the fourth pipeline pattern.** A call that fits one endpoint goes in the registry as a binding. The registry's contributing guide says what that asks for. Every documented filter the endpoint takes is an optional config property, and nothing specific to one account is hard-coded. `provides` carries every field useful for joining, filtering, scoring, or composing.

**One call per binding keeps each cost visible in the pipeline.** When `harvest/profile` moved to the registry, its second call, for recent posts, became its own binding, `harvest/recent-posts`. A pipeline pays for posts only when it has a step that asks for them ([ADR-059](/decisions#adr-059)). For the same reason, `typesafe/ask` has no option to loop over a list; walking a list is a [traverse](/concepts/types-and-traverse). An endpoint that works both as a search and once per parent record, such as people at each company, ships as two bindings. A binding declares one [role](/concepts/steps-and-roles).

**A process adapter is for a call a binding can't make**, such as OAuth, request signing, or several round trips per record ([SPEC §10a](/spec#10a-the-binding-tier--universal-steps--decided-adr-022027)). It still fetches or sends and leaves the deciding to the pipeline. It can be a registry entry too: `instantly/add-to-campaign` is a Go program the registry serves prebuilt and pinned by checksum ([ADR-063](/decisions#adr-063)). Only the project's CI builds process entries, so a community contribution is a binding.

**This costs time up front.** A registry binding takes longer than a script beside the pipeline: you write fixtures, map fields to [canonical names](/reference/fields), and wait for review. We think it's worth it, because the next pipeline installs the binding instead of writing it again.

## Where it shows up

- [Add a vendor](/start/add-a-vendor) and [Add a vendor with a binding](/guides/add-a-binding) write the binding this page recommends.
- [Publish to the registry](/guides/publish-to-registry) moves it from your project into the index.
- [Write a process adapter](/guides/process-adapter) covers the tier for calls a binding can't make.
- [AI answers, SQL decides](/patterns/ai-answers-sql-decides) applies the same split to `typesafe/ask`.
- [`gtme adapters`](/reference/cli/adapters) and the [binding manifest](/reference/binding-manifest) are the lookup pages.
