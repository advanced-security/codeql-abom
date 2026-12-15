# Checkout keeps its credential in an uploaded artifact

## Overview

Reports an artifact upload that includes a checkout with persisted credentials from an earlier step in the same job: "This artifact may contain a checkout credential." The credential can be read by anyone who can download the artifact.

## Recommendation

Set `persist-credentials: false` on the checkout, or upload only the build output rather than the workspace.

## Example

This workflow uploads the checkout, including its persisted credential:

```yaml
steps:
  - uses: actions/checkout@v4
  - uses: actions/upload-artifact@1746f4ab65b179e0ea60a494b83293b640dd5bba # v4.3.2
    with:
      name: file
      path: .
```

Disable persisted credentials when uploading the checkout:

```yaml
steps:
  - uses: actions/checkout@v4
    with:
      persist-credentials: false
  - uses: actions/upload-artifact@1746f4ab65b179e0ea60a494b83293b640dd5bba # v4.3.2
    with:
      name: file
      path: .
```

## References

- [actions/checkout: recommended permissions and credential persistence](https://github.com/actions/checkout#recommended-permissions)
- [actions/upload-artifact: uploading artifacts](https://github.com/actions/upload-artifact#usage)
- [CWE-522: Insufficiently Protected Credentials](https://cwe.mitre.org/data/definitions/522.html)
