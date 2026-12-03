# Workflow-wide id-token: write

## Overview

This query reports an explicit `id-token: write` in workflow-level permissions.
It lets jobs without their own permissions mint OIDC tokens for cloud roles
that trust the repository, rather than limiting access to the deployment job.
The query reports: `Workflow grants id-token: write to all jobs by default.`

## Recommendation

Remove `id-token: write` from workflow-level permissions and grant it on the
one job that needs it. Preserve any other permissions that jobs require.

## Example

This workflow grants OIDC token access at the workflow level:

```yaml
permissions:
  contents: read
  id-token: write
  pages: write
```

Grant it only to the job that needs it instead:

```yaml
jobs:
  deploy:
    permissions:
      id-token: write
      statuses: write
```

## References

- [GitHub Actions workflow permissions](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#permissions)
- [OpenID Connect in GitHub Actions](https://docs.github.com/en/actions/concepts/security/openid-connect)
- [CWE-250: Execution with Unnecessary Privileges](https://cwe.mitre.org/data/definitions/250.html)
