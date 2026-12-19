# CodeRabbit Review Configuration

The root `.coderabbit.yaml` symlinks to `hack/reviewcfg/.coderabbit.yaml`.
Keep review rules in project Markdown documents rather than writing policy
directly in `.coderabbit.yaml`.

## Wiring Documentation into Reviews

Match each document to the CodeRabbit setting that fits its content:

| Document type | Setting | How to configure |
| --- | --- | --- |
| Package rules (`<pkg>/README.md`) | `code_guidelines.filePatterns` | Plain path string; scopes automatically to that directory |
| Cross-package rules (`docs/*.md`) | `code_guidelines.filePatterns` | `{ files, applyTo }` mapped to the narrowest affected paths |
| Architecture walkthroughs (`docs/*.md`) | `reviews.path_instructions` | Scoped prompt stating when to read the doc and what to check |
| PR and commit checks | `reviews.pre_merge_checks` | Pass/fail check on PR metadata, separate from diff review |

Prefer colocated `<package>/README.md` files when rules only govern one subtree.
Plain `docs/` paths in `filePatterns` only apply when `docs/` itself changes, so
cross-package guidelines under `docs/` need `applyTo`. Keep `applyTo` narrow:
CodeRabbit caps how much guideline text fits in a single review and drops
`applyTo`-mapped guidelines first when that limit is reached.

Do not add descriptive architecture walkthroughs to `filePatterns`—CodeRabbit
tries to extract rigid rules from explanatory prose. Keep them in
`path_instructions` with a concrete trigger instead of a bare `"See docs/..."`,
since `path_instructions` does not pre-load referenced files.

Keep `reviews.review_details: true` enabled so review walkthroughs list applied
and skipped guideline files whenever the budget is exceeded.

## Validation

Check changes against CodeRabbit's V2 schema before submitting:

```sh
curl -fsSL https://www.coderabbit.ai/integrations/schema.v2.json -o /tmp/schema.v2.json
python3 -c '
import json, yaml, jsonschema
jsonschema.validate(yaml.safe_load(open("hack/reviewcfg/.coderabbit.yaml")), json.load(open("/tmp/schema.v2.json")))
'
```

Fork PRs read `.coderabbit.yaml` from `main`. To test unmerged config changes on
a PR, comment `@coderabbitai review --with-config` followed by a YAML block with
`inheritance: true`.
