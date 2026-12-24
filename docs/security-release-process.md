# KubeVirt Security Release Process

This document describes how the KubeVirt project handles vulnerabilities
from initial report through a patched release.
It covers the response lifecycle that sits between reporting
(see [SECURITY.md](../SECURITY.md)) and a standard patch release (see
[release-procedure.md](release-procedure.md)).

The goal is to clearly define this process so that it is consistent and reproducible,
and to minimise the gap between CVE embargo lift and an
available upstream patch by (a) developing and testing fixes privately during
the embargo and (b) cutting the release on disclosure day with a pre-checked,
urgency-driven checklist.

## Roles

These roles may be held by the same person for a small incident. All role
holders are drawn from the KubeVirt Security Team, which is defined in
[SECURITY.md](../SECURITY.md#security-team) as the members of the
[`security-team`](https://github.com/kubevirt/project-infra/blob/main/github/ci/prow-deploy/kustom/base/configs/current/orgs/orgs.yaml)
GitHub team that includes the [project Maintainers](https://github.com/kubevirt/community/blob/main/MAINTAINERS.md)
and additional trusted contributors. The team holds the GitHub Security Manager
organization role and is supported by SMEs from KubeVirt SIGs and involved
vendor security teams.

- **Security Release Coordinator (SRC)**: Owns the incident end-to-end.
  Appointed per-incident. Any maintainer may serve; by default the maintainer
  carrying security responsibility takes it or explicitly delegates. The SRC
  must be a Security Team member, because creating a draft advisory and a
  private fork requires the Security Manager role (see
  [Phase 2](#phase-2-github-security-advisory-and-private-fork)).
- **Fix Developer(s)**: Develop and test the patch in the private fork.
- **Release Cutter**: Runs `hack/release.sh`. May be the SRC or another
  maintainer with release credentials staged (see [Phase 3](#phase-3-pre-disclosure-coordination)).

## Severity and Response Guidelines

Guidance is expressed as priority expectations rather than numeric SLAs. The team
commits to relative urgency, not to hour/day deadlines it cannot consistently
meet.

| Severity | Acknowledgment | Fix development | Release after embargo lift |
| -------- | -------------- | --------------- | -------------------------- |
| Critical | Fastest; acknowledge before other security work | Prioritized above other work | As soon as practicable on disclosure day |
| High     | Prompt | Prioritized above feature work | As soon as practicable on/near disclosure day |
| Medium   | Prompt | Normal cadence, ahead of features | Follows the expedited patch process, not necessarily same-day |
| Low      | Prompt | Normal cadence | May ride the next regular patch release |

### Invoking this process
The SRC (in consultation with the security team)
decides whether an incident runs the full embargo + private-fork workflow. In
practice:

* Critical/High always do;
* Medium/Low may use the standard patch process unless there is a reason to embargo.

Severity is reassessed as understanding evolves,
i.e. if a Medium is found to be Critical during fix development then it will be escalated.

## Process
### Phase 1: Report Intake and Triage

1. Reports arrive via GitHub private vulnerability reporting (preferred) or
   `cncf-kubevirt-security@lists.cncf.io`.
   - Security Team members watch `kubevirt/kubevirt` (all activity, or at least
     "Security alerts") so that GitHub notifies them of new private reports.
   - For a report received by email, a Security Team member creates a draft
     advisory (see [Phase 2](#phase-2-github-security-advisory-and-private-fork))
     so that every incident is tracked in the same place.
   - For a report received through GitHub, post a short notice with the advisory
     link to `cncf-kubevirt-security@lists.cncf.io`, because vendor security
     teams do not receive GitHub notifications.
   - The advisory is the source of truth for the incident; mailing list threads
     link to it.
2. Following initial review of the report, 1 or more SMEs from applicable KubeVirt SIGs may
   be added for deeper assessment, as individual advisory collaborators (not
   whole teams). Based on this assessment, the team acknowledges
   the reporter promptly (urgency per [Severity and Response Guidelines](#severity-and-response-guidelines)) and adds vendor security teams if applicable.
3. Project maintainers appoint the SRC from the Security Team.
4. Triage: validate the report, assign a CVSS score/severity, and identify
   affected components and versions.
5. Determine which supported release branches need patches. Consult the current
   support matrix at
   [sig-release/releases/k8s-support-matrix.md](https://github.com/kubevirt/sig-release/blob/main/releases/k8s-support-matrix.md).
   Only currently supported releases receive security backports, however additional backports may be considered on a case-by-case basis.

### Phase 2: GitHub Security Advisory and Private Fork

> **Permissions note**  
> Drafting a GHSA, adding collaborators, creating the temporary private fork,
> merging, and publishing require admin permission on the advisory. Security
> Team members have it through the Security Manager role (as do org owners and
> repository admins). Advisory collaborators only get write permission.

1. The SRC creates a **draft** GitHub Security Advisory (GHSA) on the affected
   repository, or accepts a privately reported vulnerability with
   "Accept and open as draft".
2. Add fix developers and SIG SMEs as advisory collaborators. Security Team
   members already have access. Add individual users rather than teams, and
   only those who need access for this incident.
3. Create the temporary **private fork** from the advisory.
4. In the private fork, create a working branch for `main` plus one per affected
   release branch identified in Phase 1. Only one PR may target `main`. The
   advisory merge in Phase 4 merges *every* open PR in the private fork at
   once: release branch PRs used for review **must be closed** before that
   merge; on disclosure day their branches are pushed as public cherry-pick
   PRs instead.
5. Fix developers push commits and PRs are reviewed within the private
   fork.
6. **Testing is local-only** (Prow CI cannot run against private forks):
   - `make cluster-up && make cluster-sync` to bring up a cluster with the fix.
   - `make test` for unit tests.
   - `make functest` for targeted functional tests.
   - Reviewers are expected to explicitly confirm local test results in the PR, since CI
     signal is unavailable.
7. Stage the fix so that it is ready to merge on disclosure day.
8. **Comment visibility.** Regular comments on the advisory are visible to the
   reporter and all advisory collaborators. Confidential comments are only
   visible to people with write access to the repository, which excludes
   collaborators and Security Team members whose only access is the Security
   Manager role (read access). Use `cncf-kubevirt-security@lists.cncf.io` for
   internal discussion that must not reach the reporter. A comment cannot be
   switched between regular and confidential after posting.

### Phase 3: Pre-Disclosure Coordination

1. Coordinate the disclosure date with the reporter and involved vendor teams.
2. Request a CVE ID if not yet assigned. This can be done through the Linux Foundation
   by opening a service desk ticket. Alternatives are using the advisory's "Request CVE"
   option (GitHub acts as CNA however since late-2026 it has experienced long delays;
   if successful, the CVE stays private until the advisory is published).
   A vendor security team might already have assigned a CVE through its own CNA;
   record that ID in the advisory instead of requesting a second one.
3. Draft in advance: advisory text, announcement email, and the affected/fixed
   version lists.
4. Release readiness pre-checks (completed during embargo, not on
   disclosure day):
   - Confirm the Release Cutter's credentials are staged: GPG key file, GPG
     passphrase file, and GitHub API token file, with the corresponding env
     vars exported (see [release-procedure.md](release-procedure.md#release-tool-credentials)).
   - **Confirm there are no open `/release-blocker` labels** on `main` or any
     target release branch. An open blocker will cause the release tool to
     refuse to tag (see
     [release-procedure.md](release-procedure.md#handling-release-blockers)).
     Resolve or, if truly not a blocker, cancel it before disclosure day.
   - Pre-pull the release container so a registry hiccup doesn't stall
     disclosure day: `${KUBEVIRT_CRI} pull quay.io/kubevirtci/release-tool:latest`.
5. For multi-repo CVEs: see [Limitations & Gotchas](#limitations--gotchas), item 9.

### Phase 4: Disclosure Day Checklist (Day-0)

`${TAG}` below is the full `v`-prefixed tag (e.g. `v1.9.1`); pass it bare to the release tool.

0. **Timing.** Target a non-Friday weekday, early afternoon UTC (morning
   US Pacific, mid-late afternoon in Central Europe) to maximize maintainer availability and
   avoid weekend on-call exposure.
1. **Merge fixes.** Confirm that only the `main` PR is open in the private
   fork, then click "Merge pull request(s)" in the advisory. This merge skips
   Prow, status checks, and branch protection, so the fix lands on `main`
   without CI; watch the `main` postsubmits afterwards. Then cherry-pick/merge
   to each affected release branch. The `/cherry-pick` bot does not work from a
   private fork. These need to be done manually (see
   [Limitations & Gotchas](#limitations--gotchas), item 2).
2. **Verify CI.** Wait for Prow presubmits on the now-public cherry-pick PRs. If
   CI shows only unrelated/flaky failures and the fix was tested locally during
   the embargo, the SRC plus a second maintainer may approve with a documented
   note explaining the override.
3. **Tag releases.** For each affected branch, starting with the most recent:
   `hack/release.sh --new-tag ${TAG} --dry-run=false`
   (branch is auto-detected). Stagger tags across branches to avoid
   overloading postsubmit CI.
4. **Monitor postsubmit.** Watch the `push-release-kubevirt-tag` job at
   prow.ci.kubevirt.io. Verify artifacts on the GitHub release page and images
   on quay.io/kubevirt.
5. **Finalize releases.** In the GitHub UI, uncheck "This is a pre-release" for
   each release.
6. **Publish the GHSA.** Transition it from draft to published. Only the SRC
   publishes, and only once the fixed releases are available and the agreed
   disclosure time has passed; confirm with a second maintainer, preferably
   from a different employer, before publishing. Publishing cannot be undone:
   a published advisory can only be removed by GitHub Support, after it has
   already been distributed.
7. **Announce.** Email `kubevirt-dev@googlegroups.com` with the CVE ID,
   severity, affected/fixed versions, GHSA link, and reporter credit. Post to
   the KubeVirt `#virtualization` channel on Kubernetes Slack. Send subsequent
   message on the social channels.

## Communication Plan

| Lifecycle stage | Audience | Channel |
| --------------- | -------- | ------- |
| Acknowledgment | Reporter | Reply on intake thread (email or GitHub advisory) |
| Triage / coordination | Security team, vendor security teams | Draft advisory (source of truth) + `cncf-kubevirt-security@lists.cncf.io` |
| Disclosure coordination | Reporter, vendors, upstream | Advisory thread / direct |
| Disclosure day | All users | `kubevirt-dev@googlegroups.com`, published GHSA, `#virtualization` on Kubernetes Slack |

## Security Fix Backporting Exceptions

How the standard policy in [release-branch-backporting.md](release-branch-backporting.md)
is adapted for security fixes:

- "Merged to main first" remains the goal, but during embargo the fix is
  prepared against `main` and all affected release branches simultaneously
  in the private fork.
- Local testing substitutes for CI during embargo only. Public post-merge CI
  is still required before tagging.
- Only currently supported releases (per the support matrix) receive security
  backports.

## Limitations & Gotchas

1. Prow CI cannot run on private forks: all pre-disclosure testing is local
   (see [Phase 2](#phase-2-github-security-advisory-and-private-fork)).
2. The `/cherry-pick` bot does not work from private forks: manual cherry-picks to
   the release branches are required on disclosure day.
3. Creating the GHSA and private fork, merging, and publishing require admin
   permission on the advisory: the Security Manager role (Security Team),
   repository admin, or org owner.
4. Release cutter credentials **and** the release container image must be staged
   before disclosure day, not set up during it.
5. An open `/release-blocker` will cause the release tool to refuse to tag.
   Clear it during the embargo.
6. Stagger tags across branches to avoid overloading CI postsubmit.
7. Branch count is dynamic. Consult the support matrix for affected releases.
8. Dependency-only CVEs (Go module bumps) are lower risk but still follow this
   process when embargoed.
9. **Multi-repo CVEs.** CDI (`containerized-data-importer`) and other org repos
   share the same intake (`cncf-kubevirt-security@lists.cncf.io`), so
   cross-repo CVEs recur. Each repository has its own advisories page. For
   these: create a **separate GHSA per affected repo**, keep a single SRC
   coordinating across them, align on **one shared disclosure date**, and
   publish/announce the repos together. If a fix
   in one repo depends on another, note the ordering explicitly in the
   coordination thread.
10. The Security Team roster is the `security-team` team in the
    [kubevirt/project-infra `orgs.yaml`](https://github.com/kubevirt/project-infra/blob/main/github/ci/prow-deploy/kustom/base/configs/current/orgs/orgs.yaml).
    Changes go through a project-infra PR approved by a project maintainer. SIG
    SMEs are added per advisory as collaborators, not to the team.
11. The Security Manager role also allows changing org and repository security
    settings and dismissing security alerts. Do not change those settings
    without agreement on `cncf-kubevirt-security@lists.cncf.io`.
12. Private vulnerability reporting is enabled per repository. If it is not
    enabled on the repository a report concerns, the reporter should use the
    mailing list, and the SRC creates the draft advisory on that repository.

## Retrospective

Within 2 weeks of disclosure, the SRC writes a brief retrospective
(what happened, timeline, what to improve) and:

- files it as a tracking issue (or shares it on the maintainer list), so it is
  not lost, and
- opens a PR updating this document if the incident surfaced any process gaps.
