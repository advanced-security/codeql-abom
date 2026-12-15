# Checkout keeps its credential in an uploaded artifact

## Overview

Reports an artifact upload whose literal path includes the credential file of a checkout with persisted credentials from an earlier step in the same job: "This artifact may contain a checkout credential." The credential can be read by anyone who can download the artifact. Uploading only a build directory outside the checkout's `.git` directory is not reported. The query also recognizes `${{ github.workspace }}` paths and exclusions ending in `/**`, but does not resolve other expressions or glob patterns.

## Recommendation

Set `persist-credentials: false` on the checkout, or upload only the build output rather than the workspace.

## Example

This workflow uploads the checkout, including its persisted credential:

```yaml
steps:
  - uses: actions/checkout@v4
  - uses: actions/upload-artifact@v4
    with:
      name: file
      path: .
```

Upload only the build output instead:

```yaml
steps:
  - uses: actions/checkout@v4
  - uses: actions/upload-artifact@v4
    with:
      path: dist
```

## References

- [actions/checkout: recommended permissions and credential persistence](https://github.com/actions/checkout#recommended-permissions)
- [actions/upload-artifact: uploading artifacts](https://github.com/actions/upload-artifact#usage)
- [CWE-522: Insufficiently Protected Credentials](https://cwe.mitre.org/data/definitions/522.html)
