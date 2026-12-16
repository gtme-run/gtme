---
name: Write a process adapter
description: Write an adapter as a small program that speaks the wire protocol, for a vendor call a YAML binding can't make, and run a pipeline through it
for: "Reaching your vendor takes several calls per record, a signed request, or an OAuth exchange, so a binding can't express it, and you're ready to write a short script."
learn:
  - "write the manifest.json that gtme plan reads"
  - "write a program that reads and writes NDJSON messages, and test it by hand"
  - "put the adapter where gtme finds it, then plan, simulate, and run it"
  - "what gtme checks in your program's output, and what happens when it's wrong"
order: 18
roles: [extender]
links:
  - to: /concepts/adapter-tiers
    type: depends-on
    description: The test for when a job needs a process adapter instead of a binding, and the manifest surface both tiers share
  - to: /concepts/pipeline
    type: relates-to
    description: The pipeline file whose enrich step names the process adapter by its id
  - to: /patterns/pipeline-decides
    type: relates-to
    description: Why the adapter only fetches and the routing is a sql/transform step
  - to: /concepts/facts
    type: relates-to
    description: Each field the program returns becomes a fact with the adapter and version as its source
  - to: /start/add-a-vendor
    type: relates-to
    description: Writes the first tier, a binding, for a plain HTTP vendor API
  - to: /guides/add-a-binding
    type: relates-to
    description: The full binding walkthrough; start there if your vendor is a documented HTTP API
  - to: /concepts/steps-and-roles
    type: relates-to
    description: The manifest's role decides which messages the program receives and must send
  - to: /concepts/canonical-fields
    type: relates-to
    description: Every field in needs and provides is canonical for the entity type or carries a prefix
  - to: /concepts/gate-ladder
    type: relates-to
    description: Plan reads the manifest, simulate runs the program for real, and armed writes to the ledger
  - to: /concepts/ledger
    type: relates-to
    description: The runner writes what the program returns, and the program never touches the ledger
  - to: /concepts/campaign-is-a-folder
    type: relates-to
    description: A bundle carries bindings and doesn't carry a process adapter
  - to: /reference/cli/adapters
    type: relates-to
    description: Lists installed adapters with their kind and source
  - to: /reference/wire-protocol
    type: relates-to
    description: Every message the program and the runner exchange, with its fields
  - to: /spec#5-wire-protocol--decided
    type: decided-by
    description: The message contract, the rule to ignore unknown types, empty records, and output validation against provides
  - to: /spec#6-adapter-manifest--decided
    type: decided-by
    description: The manifest keys, the discovery folder holding manifest.json and run, and credential injection
  - to: /spec#10a-the-binding-tier--universal-steps--decided-adr-022027
    type: decided-by
    description: The graduation rule, where the logic that graduates a binding is what reaching the vendor takes
  - to: /decisions#adr-069
    type: decided-by
    description: Adapters fetch and send, and decisions about records are SQL steps in the pipeline
  - to: /decisions#adr-026
    type: decided-by
    description: Whoever defines an adapter's contract names it
---

# Write a process adapter

**Goal: a Python script that fetches company data, and a [pipeline](/concepts/pipeline) that routes contacts on it in SQL.**

The vendor is a company directory with two endpoints. One looks a domain up and returns the company's id. The other takes that id and returns the company's size and region.

Each record needs both calls, and the second call is built from the first one's response. A binding makes one request per record, so reaching this vendor takes a program ([SPEC §10a](/spec#10a-the-binding-tier--universal-steps--decided-adr-022027)). That's a *process adapter*: a program in any language that exchanges records with gtme as NDJSON, newline-delimited JSON with one object per line.

The program fetches and decides nothing. Which rep gets the contact is a `sql/transform` step in the pipeline, where you can read the rule and change it ([Adapters fetch, the pipeline decides](/patterns/pipeline-decides)).

## Before you start

- **Read [Two adapter tiers](/concepts/adapter-tiers)** for the test between the tiers. If your vendor is a documented HTTP API with one call per record, [Add a vendor with a binding](/guides/add-a-binding) is the shorter path.
- **You need** gtme, Python 3, and `curl` on your `PATH`. On macOS, `python3` comes with the Xcode Command Line Tools. Any language works; this guide uses Python because the script is short.
- **This guide spends $0 and sends nothing past your own machine.** The directory is a local web server you start in step 2, so you need no account, and the pipeline's last step writes a local `routed.csv`.

## Steps

1. Make a project folder with its own [ledger](/concepts/ledger), put its `adapters` folder on the search path, and fetch a practice CSV:

    ```sh
    mkdir -p enrich/adapters/directory-company && cd enrich
    export GTME_LEDGER=$PWD/ledger.db
    export GTME_ADAPTER_PATH=$PWD/adapters
    curl -fsSLO https://raw.githubusercontent.com/gtme-run/gtme/main/examples/contacts.csv
    ```

    gtme searches `GTME_ADAPTER_PATH` before `~/.gtme/adapters`. Set it in every shell you run gtme from.

1. Start a stand-in for the directory. It knows two of the three companies in the CSV, and Python's built-in web server serves its responses on port `8765`:

    ```sh
    mkdir -p directory/lookup directory/companies
    echo '{"id": "c_101"}' > directory/lookup/acme.com.json
    echo '{"id": "c_102"}' > directory/lookup/globex.io.json
    echo '{"name": "Acme", "employees": 1800, "region": "NA"}' \
        > directory/companies/c_101.json
    echo '{"name": "Globex", "employees": 240, "region": "EMEA"}' \
        > directory/companies/c_102.json
    python3 -m http.server 8765 --bind 127.0.0.1 \
        --directory directory 2>/dev/null &
    ```

    Try both calls for Acme:

    ```sh
    curl -s http://127.0.0.1:8765/lookup/acme.com.json
    curl -s http://127.0.0.1:8765/companies/c_101.json
    ```

    The output is the following:

    ```
    {"id": "c_101"}
    {"name": "Acme", "employees": 1800, "region": "NA"}
    ```

    A domain the directory doesn't know returns a `404`, as initech.dev does.

1. Write the manifest, `adapters/directory-company/manifest.json`:

    ```json
    {
      "id": "directory/company",
      "version": 1,
      "role": "enrich",
      "entity_type": "person",
      "needs": {
        "type": "object",
        "required": ["company_domain"],
        "properties": {
          "company_domain": {"type": "string"}
        }
      },
      "provides": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "directory.company_id": {"type": "string"},
          "directory.employees": {"type": "integer", "minimum": 0},
          "directory.region": {"type": "string", "enum": ["NA", "EMEA", "APAC", "LATAM"]}
        }
      },
      "config_schema": {
        "type": "object",
        "additionalProperties": false,
        "required": ["base_url"],
        "properties": {
          "base_url": {"type": "string"}
        }
      },
      "freshness_days": 30,
      "cost_estimate_usd": 0
    }
    ```

    The manifest is the whole contract `gtme plan` sees ([SPEC §6](/spec#6-adapter-manifest--decided)). `role: enrich` means records come in and fields go out. `needs` is the one field the program reads, `provides` is what it writes, and `config_schema` is what a step may set under `with:`. All three are JSON Schema: `required` lists fields that must be present, `enum` lists the only allowed values, and `additionalProperties: false` refuses any field not listed.

    Every field name is a [canonical field](/concepts/canonical-fields) or carries a prefix. Whoever defines the contract names it ([ADR-026](/decisions#adr-026), a decision record), so a real vendor's adapter carries the vendor's name.

    The folder's name is the id with the slash as a dash. `freshness_days` lets a rerun within 30 days reuse what was fetched. A real directory takes a key: declare it under `credentials`, and gtme passes it in as an environment variable. A paid one also sends a `COST` message per record.

1. Write the program, `adapters/directory-company/run`:

    ```python
    #!/usr/bin/env python3
    # directory/company: look a company up by domain, then fetch its record.
    # Two calls per record, the second built from the first's response, which a
    # binding can't make. It decides nothing about the person.

    import json
    import os
    import sys
    import urllib.error
    import urllib.request

    HERE = os.path.dirname(os.path.abspath(__file__))
    with open(os.path.join(HERE, "manifest.json")) as f:
        PROVIDES = json.load(f)["provides"]


    def send(msg):
        print(json.dumps(msg), flush=True)


    def get(url):
        with urllib.request.urlopen(url, timeout=10) as resp:
            return json.load(resp)


    def fetch(base, domain):
        try:
            company_id = get(f"{base}/lookup/{domain}.json")["id"]
        except urllib.error.HTTPError as e:
            if e.code == 404:
                return {}  # not in the directory
            raise
        company = get(f"{base}/companies/{company_id}.json")
        return {"directory.company_id": company_id,
                "directory.employees": company["employees"],
                "directory.region": company["region"]}


    base = ""
    fetched = 0
    for line in sys.stdin:
        msg = json.loads(line)
        if msg["type"] == "OPEN":
            base = msg["config"]["base_url"].rstrip("/")
            send({"type": "SCHEMA", "provides": PROVIDES})
        elif msg["type"] == "RECORD":
            fields = fetch(base, msg["fields"]["company_domain"])
            send({"type": "RECORD", "key": msg["key"], "fields": fields})
            fetched += 1 if fields else 0
        elif msg["type"] == "END":
            break
        # Ignore any other message type, as the protocol requires.

    send({"type": "LOG", "level": "info", "msg": f"found {fetched} company(ies)"})
    send({"type": "END"})
    ```

    Make it executable:

    ```sh
    chmod +x adapters/directory-company/run
    ```

    That's the [wire protocol](/reference/wire-protocol) for an enrich step ([SPEC §5](/spec#5-wire-protocol--decided)). gtme sends `OPEN` with the step's `with:` values, one `RECORD` per person, and `END`. The program replies with `SCHEMA` first, then a `RECORD` per person echoing the `key` it was handed, and `END`. A `RECORD` with empty `fields` means the program found nothing for that person, and the receipt counts it `empty`.

    Standard output carries messages only. Write debugging text to standard error, `print(..., file=sys.stderr)` in Python, which gtme prints prefixed with the folder name. A program that exits non-zero fails the records it hadn't replied to, and the run reports the exit status. That's what happens here if the directory is down.

1. Test the program by hand before gtme runs it. Save these three lines as `jane.ndjson`. They're what gtme sent for Jane, copied from a real run:

    ```json
    {"type":"OPEN","step_id":"company","run_id":"01MA077Z6XM6KAHDJY8PE11VKT","config":{"base_url":"http://127.0.0.1:8765"},"accepts":["ERROR"]}
    {"type":"RECORD","key":{"entity_type":"person","identity_key":"jane.doe@acme.com"},"fields":{"company_domain":"acme.com"}}
    {"type":"END"}
    ```

    The `RECORD` carries only `company_domain`, the one field `needs` declares, although gtme knows Jane's name, email, and title too. The `key` is Jane's [identity key](/concepts/identity-keys), and the program echoes it back unchanged. For your own adapter, write these lines by hand from your manifest's `needs`. Pipe the file in:

    ```sh
    adapters/directory-company/run < jane.ndjson
    ```

    The output is the following:

    ```
    {"type": "SCHEMA", "provides": {"type": "object", "additionalProperties": false, "properties": {"directory.company_id": {"type": "string"}, "directory.employees": {"type": "integer", "minimum": 0}, "directory.region": {"type": "string", "enum": ["NA", "EMEA", "APAC", "LATAM"]}}}}
    {"type": "RECORD", "key": {"entity_type": "person", "identity_key": "jane.doe@acme.com"}, "fields": {"directory.company_id": "c_101", "directory.employees": 1800, "directory.region": "NA"}}
    {"type": "LOG", "level": "info", "msg": "found 1 company(ies)"}
    {"type": "END"}
    ```

1. Check that gtme finds it:

    ```sh
    gtme adapters
    ```

    The output is similar to the following:

    ```
    ID                 VERSION  ROLE    KIND     SOURCE
    directory/company  1        enrich  process  installed by hand
    ```

    `gtme adapters verify` runs a binding's recorded responses, so it doesn't apply here. For a process adapter, the hand test and simulate are the checks.

1. Save the pipeline as `route.yaml`:

    ```yaml
    name: route
    version: 1

    source:
      use: csv/source
      with:
        path: contacts.csv
        columns: { full_name: Full Name, email: Email, title: Title, company_domain: Company Website }

    steps:
      - id: company
        use: directory/company
        with:
          base_url: http://127.0.0.1:8765

      - id: owner
        use: sql/transform
        with:
          uses: [directory.employees, directory.region]
          provides: [territory.owner]
          query: >
            SELECT p.id AS identity_id,
                   CASE WHEN CAST(e.value AS INTEGER) >= 1000 THEN 'Dana'
                        WHEN r.value = 'EMEA' THEN 'Luis'
                        ELSE 'Priya' END AS "territory.owner"
            FROM identities p
            LEFT JOIN current_values e ON e.identity_id = p.id AND e.field = 'directory.employees'
            LEFT JOIN current_values r ON r.identity_id = p.id AND r.field = 'directory.region'
            WHERE p.entity_type = 'person'

      - id: out
        use: csv/deliver
        with:
          path: routed.csv
        variables:
          owner: territory.owner
        idempotency: email
    ```

    `company` fetches, `owner` decides, and `out` writes a row per person. The rule sits in the query. A company with 1,000 or more employees goes to Dana, and an EMEA company goes to Luis. Everyone else goes to Priya, including a company the directory doesn't know. `idempotency: email` writes each person to this file once, however many times the pipeline runs.

1. Plan it:

    ```sh
    gtme plan route.yaml
    ```

    The output is similar to the following:

    ```
    pipeline route (version 1)
    ...
    2. company [enrich] — directory/company@1 (external: /tmp/you/enrich/adapters/directory-company)
         entity:    person
         reads:     company_domain
         requires:  company_domain
         provides:  directory.company_id, directory.employees, directory.region
         cache:     30d
         est/record: $0.0000
    ...
    plan ok — nothing has been spent
    ```

    Plan read the manifest without starting the program. It checked the `with:` block against `config_schema`, and that `company_domain` exists by this step.

1. Run it under simulate:

    ```sh
    gtme run route.yaml --simulate
    ```

    The output is similar to the following:

    ```
    simulate: recorded responses only — no network, no spend, nothing sends, nothing persists
    run 01MA077TKB7NK76X3715RK2YHV (route)
    source [info]: read 3 rows from contacts.csv
    source: sourced 3 records
    company [info]: found 0 company(ies)
    company [info]: found 1 company(ies)
    company [info]: found 1 company(ies)
    company: 3 in, 2 out, 1 empty, 0 cached, 0 filtered, 0 failed
    owner: 3 in, 3 out, 0 cached, 0 filtered, 0 failed
    out: 3 in, 0 out, 0 cached, 0 filtered, 0 failed, 3 held (dry run)

    run 01MA077TKB7NK76X3715RK2YHV — done (SIMULATED — recorded responses only; nothing sent, nothing persisted)
    step     adapter            in  out  empty  cached  filtered  failed  cost  avoided
    source   csv/source         0   3    -      0       -         -       $0    -
    company  directory/company  3   2    1      0       -         -       $0    -
    owner    sql/transform      3   3    -      0       -         -       $0    -
    out      csv/deliver        3   0    -      0       -         -       $0    -
    out: resolved variables for 3 record(s) — review, then run again without --dry-run to arm:
      jane.doe@acme.com
        owner: "Dana"
      bob@globex.io
        owner: "Luis"
      carol@initech.dev
        owner: "Priya"
    total: $0 spent
    ```

    The three `found` lines are three copies of your program: the runner splits a step's records across parallel sessions. Carol's company isn't in the directory, so `company` counted her `empty`, and the SQL still gave her an owner.

    Simulate held every deliver step the way a dry run does, so `out` wrote no rows. This guide skips the dry-run rung of the [gate ladder](/concepts/gate-ladder) because nothing here spends. Simulate ran your program for real because it declares no credential, so it called the local directory despite the `no network` line. A program that declares `credentials` doesn't run under simulate; the [receipt](/concepts/runs-and-receipts) reports it as a simulation gap.

1. Optional: see what happens when the vendor changes a response. Make the directory return a region `provides` doesn't allow, and simulate again:

    ```sh
    echo '{"name": "Globex", "employees": 240, "region": "Europe"}' \
        > directory/companies/c_102.json
    gtme run route.yaml --simulate
    ```

    The receipt ends with something similar to the following:

    ```
    ...
    step     adapter            in  out  empty  cached  filtered  failed  cost  avoided
    source   csv/source         0   3    -      0       -         -       $0    -
    company  directory/company  3   1    1      0       -         1       $0    -
    owner    sql/transform      2   2    -      0       -         -       $0    -
    out      csv/deliver        2   0    -      0       -         -       $0    -
    company: 1 failed — output does not match provides: jsonschema: '/directory.region' does not validate with file:///tmp/you/enrich/directory/company/provides#/properties/directory.region/enum: value must be one of "NA", "EMEA", "APAC", "LATAM"
    ...
    ```

    The runner checks every `RECORD` against `provides` before it writes anything, fails the records that don't match, and carries on with the rest. Put the region back:

    ```sh
    echo '{"name": "Globex", "employees": 240, "region": "EMEA"}' \
        > directory/companies/c_102.json
    ```

1. Run it armed, with no flag. This writes to the ledger and to `routed.csv`, and spends nothing:

    ```sh
    gtme run route.yaml
    ```

    The output is similar to the following:

    ```
    run 01MA0787QJG5SRHE30TS6TB0GM (route)
    ...
    run 01MA0787QJG5SRHE30TS6TB0GM — done
    step     adapter            in  out  empty  cached  filtered  failed  cost  avoided
    source   csv/source         0   3    -      0       -         -       $0    -
    company  directory/company  3   2    1      0       -         -       $0    -
    owner    sql/transform      3   3    -      0       -         -       $0    -
    out      csv/deliver        3   3    -      0       -         -       $0    -
    total: $0 spent
    ```

    Read the file:

    ```sh
    cat routed.csv
    ```

    The output is the following:

    ```
    identity_key,owner
    jane.doe@acme.com,Dana
    bob@globex.io,Luis
    carol@initech.dev,Priya
    ```

## What you have now

**A program that fetches, a rule you can read in the pipeline, and facts from both in the ledger.** Each [fact](/concepts/facts) names what produced it:

```sh
gtme query "SELECT DISTINCT field, source FROM current_values \
    WHERE field LIKE 'directory.%' OR field LIKE 'territory.%'"
```

The output is the following:

```
{"field":"directory.company_id","source":"directory/company@1"}
{"field":"directory.employees","source":"directory/company@1"}
{"field":"directory.region","source":"directory/company@1"}
{"field":"territory.owner","source":"sql/transform @ aea5d67c626e"}
4 rows
```

Your program never opened the ledger; the runner wrote what it returned. Bump `version` in the manifest when you change what the program returns, so old and new facts stay distinguishable. The owner's source is the hash of the query that computed it.

To change the rule, edit the query, not the program. Change `1000` to `200` and run again, and Bob moves to Dana while `company` reads both companies from the cache and calls the directory only for Carol:

```
company  directory/company  3   0    1      2       -         -       $0    $0.0000
```

`idempotency: email` keeps `routed.csv` as it is; point `path:` at a new file for a fresh list.

The folder `adapters/directory-company` is the whole adapter. Commit it with the pipeline. It doesn't travel inside a [bundle](/concepts/campaign-is-a-folder), so whoever runs your campaign installs it from there by hand. To use it from every folder on this machine, copy it to `~/.gtme/adapters/directory-company`. Stop the stand-in directory with `kill %1`.

To have Claude Code write one for your own vendor, paste this line from the `enrich` folder:

```text
Using adapters/directory-company as the model, write a gtme process adapter with id ID that JOB. It only fetches: put any filter, score, or pick in a sql/transform or sql/filter step instead. Test its run file by piping OPEN, RECORD, and END lines into it, then plan and simulate a pipeline through it with GTME_ADAPTER_PATH set to the adapters folder. If it needs an API key, declare it under credentials and tell me the variable name. Don't arm anything.
```

Replace the following:

- `ID`: the adapter's id, such as `directory/company`
- `JOB`: what the adapter fetches and from where, starting with a verb

## Next

- [Steps and roles](/concepts/steps-and-roles) says what each role does, which decides the messages a program for it sends.
