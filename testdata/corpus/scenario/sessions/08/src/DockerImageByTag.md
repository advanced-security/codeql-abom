# Container action referenced by a tag

## Overview

A `docker://` step that uses a tag, including the implicit `latest` tag, can run a different image if the publisher moves that tag. This query reports such steps with: "Pin this container action to an image digest."

## Recommendation

Name the image by its sha256 digest. Resolve the digest from a trusted source and update it deliberately when upgrading.

## Example

Non-compliant:

```yaml
- uses: docker://alpine:3.20
```

Compliant:

```yaml
- uses: docker://alpine@sha256:4bcff63911fcb4448bd4fdacec207030997caf25e9bea4045fa6c8c44de311d1
```

A tag accompanied by a digest is also pinned. This query concerns step actions, not job containers or services.

## References

- [GitHub Actions workflow syntax: jobs.\<job_id\>.steps\[*\].uses](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#jobsjob_idstepsuses)
- [Docker image digests](https://docs.docker.com/dhi/core-concepts/digests/)
