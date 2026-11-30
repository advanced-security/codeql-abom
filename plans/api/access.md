# Who may use a hosted instance, and how each permission is checked where it is used

**Status:** Built: people sign in through an OpenID Connect provider or through GitHub with the
reading App, every route and command is a signed decision checked against the caller's role, the
controls on Settings → Accounts that a role does not allow are offered disabled, sessions are kept by
digest so a restart signs nobody out, and without sign-in the binary listens on loopback alone. What
is open is a role removed on a real organization, the controls elsewhere that are refused only once
pressed, and who may read the record.

## Why this exists

The reported defect was that the command line declared scope the interface would refuse. It was a
check at one producer trusted by every consumer, so every use of a permission now verifies a signed
decision, and every entry point reaches the same decision. A hosted instance is reached by AppSec,
Cyber, Risk and Audit, who will not accept an interface anyone on the network can read or change.

## Pending

1. **A role taken away within the window, on a real organization.** GitHub sign-in reads a role again
   before a change once it is older than `--github-role-refresh`; an identity provider's session
   lasts an hour, since its roles are read only at sign-in. Remove a second account from
   `has-ghas/security` while it is signed in, and show its next change is refused within five
   minutes; do the same through an identity provider within the hour. Only a second account can.
   Depends on nothing.
2. **Every control a role does not allow is offered disabled.** The Accounts tab's controls are
   wrapped in `Guarded`, which names the role a control needs before it is pressed. Discovery's
   controls and pools, the top bar's start, code scanning, agent-session tools, pruning, suites,
   named views, query requests, runs and exports are still offered to every role and refused by the
   server once pressed. Wrap each, and extend `RoleRefusalTests` to every control that changes
   something.
3. **Who may read the record.** Every role reads everything, including `/api/audit/authz`, which
   names every principal, and authoring transcripts. Decide whether reading the log and transcripts
   is an operation of its own, for an operator or an administrator.

## The constraints that must not be broken

**Verification happens where a permission is used, not where it was granted.** A consumer that acts
on a row because a producer checked it is the defect this plan exists to remove.

**Unknown is not permission.** An eligibility, role or licence that could not be read refuses, and
says it could not be read; it never reads as granted. A role GitHub cannot be asked about is no role
for a change.

**A person is named by what their provider keeps for them.** Decisions record the issuer and subject,
or the GitHub account ID, with what they were called as evidence; an address or login that can change
is never the identity.

**A signature is never made over a decision nobody made.** No migration, retry or repair signs on
someone's behalf. A declaration no decision holds for stays inert until someone makes it again.

**The log is evidence, so nothing edits it.** Corrections are new entries.

**This is not a claim against a compromised coordinator.** A process that holds the signing key can
sign anything; the log makes that visible after the fact.

## Verification

- After a provider removes a role, a change made with it is refused within the window in 1.
- A restart of `serve` leaves a signed-in session signed in.
- Signed in as a viewer, no control on any page that changes something is offered enabled.
