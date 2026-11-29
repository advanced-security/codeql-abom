# ABOM on Kubernetes, past kind

**Status:** Built and drilled on kind: a coordinator and four pools of Jobs, each pool its own
ServiceAccount, SPIFFE identity and egress listener, each attempt its own key held by an attestor
beside its worker, under Pod Security `restricted` and enforced NetworkPolicies. Not yet run on a
cloud.

## Why this exists

A hosted instance runs CodeQL in parallel without the coordinator, which holds the store and signs
every decision, competing with it. [Deploy on Kubernetes](../../docs/deployment/kubernetes.md) says how
to run it; this plan holds what stands between that and a production deployment.

## Pending

1. **EKS, end to end.** Follow the [runbook](../../docs/deployment/kubernetes.md#on-eks) on a real
   account, fixing it wherever it is wrong, through every item of its checklist. The KMS signer, the
   per-pool IAM roles and whether Pod Identity honors `eks.amazonaws.com/skip-containers` are exercised
   here first. Depends on an AWS account.
2. **Published images and chart.** Today you build the one image yourself. Decide whether it splits
   into interface, coordinator and worker images, then publish multi-architecture images by digest
   with SBOMs and signatures, and the chart as an OCI artifact naming them. Depends on the first
   regular [release](releases.md).

Scaling past kind's measurements is [its own plan](scale.md).

## The constraints that must not be broken

**Only the coordinator holds the store.** No worker opens the database or receives its credential;
results reach it as signed attestations through the object store.

**A pool's identity confines it.** Each pool's ServiceAccount, SPIFFE identity, object-store prefix
and cloud role reach its own attempts and nothing else, so one pool's worker cannot read or forge
another's.

**An attempt's key confines it.** A report or a result is accepted only signed by both its pool's
identity and the key its grant names, so one attempt's worker cannot forge another's.

**A worker holds nothing that signs.** The attestor beside it alone holds the identity, the attempt's
key and the object-store credential, and reads only what the grant binds; a worker reads what a
repository or an agent wrote, so whatever it can be made to read must not be able to sign.

**Nothing is exposed without sign-in.** Without it the coordinator listens on loopback and only a
port-forward reaches it; the chart refuses an ingress otherwise.

**Health is the process answering.** A paused crawl, GitHub's availability or an expensive summary
never decides liveness.

## Verification

- Every item of the runbook's checklist on EKS.
- An image and chart published by digest install from the registry alone, and verify against their
  signatures.
