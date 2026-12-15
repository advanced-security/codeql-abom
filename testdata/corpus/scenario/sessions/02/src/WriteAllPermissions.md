# Workflow or job grants write-all

## Overview

A workflow or job with `permissions: write-all` grants its token write access to every available permission, potentially allowing steps to change repository contents, packages, and deployments. The query reports the value with the message: "Workflow or job grants write-all permissions."

## Recommendation

Name only the permissions the workflow or job needs, such as `contents: read`. Set permissions at the job level when different jobs need different access.

## Example

This job grants all write permissions:

```yaml
jobs:
  test:
    permissions: write-all
    runs-on: ubuntu-latest
    steps:
      - run: echo test
```

Grant only the required access instead:

```yaml
jobs:
  package:
    needs: build
    runs-on: ubuntu-latest
    permissions:
      contents: read
    steps:
      - run: echo package
```

## References

- [GitHub Actions workflow syntax: permissions](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#permissions)
