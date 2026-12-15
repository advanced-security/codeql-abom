# Reusable workflow call passes secrets: inherit

## Overview

Reports a reusable workflow call whose `secrets` value is `inherit`, including
calls to local workflows and quoted YAML values. This passes every secret the
caller can read to the called workflow, rather than only the secrets it needs.
The message is: "Pass only the secrets this reusable workflow needs, by name."
Explicit secret mappings and calls without secrets are not reported.

## Recommendation

Pass the called workflow only the secrets it uses, by name.

## Example

Non-compliant:

```yaml
jobs:
  release:
    uses: example-org/shared-ci/.github/workflows/publish.yml@v3
    secrets: inherit
```

Compliant:

```yaml
jobs:
  release:
    uses: example-org/shared-ci/.github/workflows/publish.yml@v3
    secrets:
      npm-token: ${{ secrets.NPM_TOKEN }}
```

## References

- [Passing secrets to a reusable workflow](https://docs.github.com/en/actions/sharing-automations/reusing-workflows#passing-inputs-and-secrets-to-a-reusable-workflow)
- [CWE-200: Exposure of Sensitive Information to an Unauthorized Actor](https://cwe.mitre.org/data/definitions/200.html)
