# Container action referenced by a tag

## Overview

Reports `docker://` step images referenced by a tag without a digest as "Container image tag can be changed; pin the image by digest." A publisher can move a tag to a different image, changing the code run by the workflow. Images without an explicit tag are not reported.

## Recommendation

Name the image by its sha256 digest.

## Example

Non-compliant:

```yaml
- uses: docker://alpine:3.20
```

Compliant:

```yaml
- uses: docker://alpine@sha256:4bcff63911fcb4448bd4fdacec207030997caf25e9bea4045fa6c8c44de311d1
```

## References

- [GitHub Actions workflow syntax: jobs.<job_id>.steps[*].uses](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#jobsjob_idstepsuses)
- [Docker image digests](https://docs.docker.com/dhi/core-concepts/digests/)
