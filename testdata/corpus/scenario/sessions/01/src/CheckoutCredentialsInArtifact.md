# Checkout keeps its credential in an uploaded artifact

## Overview

An artifact upload can expose a checkout's persisted credential when it includes
the checkout's `.git` directory. This query reports an upload following a
checkout in the same job when the checkout has not disabled credential
persistence and the configured upload path includes the checkout. It reports:
`The uploaded artifact can contain persisted checkout credentials.`

The query uses statically recognizable paths and does not verify whether the
upload action version includes hidden files or whether a later step removes
the credential. Dynamic paths and expressions are not resolved.

## Recommendation

Set `persist-credentials: false` on the checkout, or upload only the build
output rather than the workspace. Excluding `.git` from the artifact also
prevents it from being uploaded.

## Example

The following upload selects the checkout with persisted credentials:

```yaml
steps:
  - uses: actions/checkout@v4
  - uses: actions/upload-artifact@v4
    with:
      path: .
```

Disable persistence to avoid keeping the credential in the checkout:

```yaml
steps:
  - uses: actions/checkout@v4
    with:
      persist-credentials: false
  - uses: actions/upload-artifact@v4
    with:
      path: .
```

## References

- [actions/checkout](https://github.com/actions/checkout)
- [actions/upload-artifact](https://github.com/actions/upload-artifact)
- [CWE-522: Insufficiently Protected Credentials](https://cwe.mitre.org/data/definitions/522.html)
