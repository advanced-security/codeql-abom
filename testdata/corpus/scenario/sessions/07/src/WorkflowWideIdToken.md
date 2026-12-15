# Workflow-wide id-token: write

## Overview

Reports an explicit top-level `id-token: write` permission as "Workflow grants id-token write permission to jobs by default." This allows jobs that inherit workflow permissions to mint OIDC tokens for cloud roles that trust the repository. Job-level grants are not reported.

## Recommendation

Remove `id-token: write` from the workflow-level permissions and grant it only to the job that needs it. Preserve any other permissions that job requires.

## Example

Non-compliant:

```yaml
permissions:
  contents: read
  id-token: write
  pages: write
```

Compliant:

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

- [GitHub Actions workflow permissions](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#permissions)
- [OpenID Connect in GitHub Actions](https://docs.github.com/en/actions/concepts/security/openid-connect)
