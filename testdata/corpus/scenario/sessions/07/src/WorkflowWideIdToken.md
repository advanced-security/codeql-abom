# Workflow-wide id-token: write

## Overview

An explicit `id-token: write` in workflow-level permissions allows jobs to mint OIDC tokens, potentially assuming cloud roles that trust the repository. The query reports the value with the message: "Workflow grants id-token write permission."

## Recommendation

Grant `id-token: write` only on the job that needs it, and give other jobs only the permissions they require.

## Example

This workflow grants OIDC token access at the workflow level:

```yaml
permissions:
  contents: read
  id-token: write
  pages: write
```

Grant it to the relevant job instead:

```yaml
jobs:
  deploy:
    permissions:
      id-token: write
      statuses: write
    runs-on: ubuntu-latest
    steps:
      - run: echo deploy
```

## References

- [GitHub Actions workflow syntax: permissions](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#permissions)
- [OpenID Connect in GitHub Actions](https://docs.github.com/en/actions/concepts/security/openid-connect)
