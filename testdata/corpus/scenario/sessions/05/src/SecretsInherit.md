# Reusable workflow call passes secrets: inherit

## Overview

Reports a reusable workflow call that uses `secrets: inherit` as "Reusable workflow call inherits all available secrets." This passes every secret available to the caller, potentially exposing secrets the called workflow does not need.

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

- [Passing secrets to reusable workflows](https://docs.github.com/en/actions/how-tos/reuse-automations/reuse-workflows#passing-inputs-and-secrets-to-a-reusable-workflow)
- [CWE-200: Exposure of Sensitive Information to an Unauthorized Actor](https://cwe.mitre.org/data/definitions/200.html)
