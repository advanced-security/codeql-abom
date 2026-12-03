# Reusable workflow call passes secrets: inherit

## Overview

This query reports reusable workflow calls that use `secrets: inherit`. This
passes every secret available to the caller, rather than only the secrets the
called workflow needs. The query reports: `Reusable workflow call passes all
available secrets using inherit.`

## Recommendation

Pass the called workflow only the secrets it uses, by name.

## Example

This call passes all available secrets:

```yaml
jobs:
  release:
    uses: example-org/shared-ci/.github/workflows/publish.yml@v3
    secrets: inherit
```

Pass the required secret explicitly instead:

```yaml
jobs:
  release:
    uses: example-org/shared-ci/.github/workflows/publish.yml@v3
    secrets:
      npm-token: ${{ secrets.NPM_TOKEN }}
```

## References

- [Passing secrets to a reusable workflow](https://docs.github.com/en/actions/how-tos/reuse-automations/reuse-workflows#passing-inputs-and-secrets-to-a-reusable-workflow)
- [CWE-200: Exposure of Sensitive Information to an Unauthorized Actor](https://cwe.mitre.org/data/definitions/200.html)
