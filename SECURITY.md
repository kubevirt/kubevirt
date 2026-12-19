# Security Policy

## Reporting a Vulnerability

The KubeVirt project treats security vulnerabilities seriously, so we
strive to take quick action when required.

The project requests that security issues be disclosed in a responsible
manner to allow adequate time to respond.  If a security issue or
vulnerability has been found, please report it privately using
[GitHub private vulnerability reporting](https://github.com/kubevirt/kubevirt/security/advisories/new).
See the GitHub documentation on
[privately reporting a security vulnerability](https://docs.github.com/en/code-security/security-advisories/guidance-on-reporting-and-writing-information-about-vulnerabilities/privately-reporting-a-security-vulnerability#privately-reporting-a-security-vulnerability)
for details.

Please include as much information as possible with the report. The
following details assist with analysis efforts:
  - Description of the vulnerability
  - Affected component (version, commit, branch etc)
  - Affected code (file path, line numbers)
  - Exploit code

Any confidential information disclosed to the security team will be
handled appropriately to prevent misuse or accidental disclosure.

## Security Notices

Security notices will be sent to the kubevirt-dev@googlegroups.com
mailing list and published to the
[Security Advisories](https://github.com/kubevirt/kubevirt/security/advisories)
page.

## Security Release Process

See the KubeVirt [docs/security-release-process.md](docs/security-release-process.md)
for how the KubeVirt security team handles vulnerability reports, develops
fixes during embargo periods, and cuts security releases.

## Security Team

The security team consists of the members of the `security-team` team in the
KubeVirt GitHub organization, defined in
[kubevirt/project-infra](https://github.com/kubevirt/project-infra/blob/main/github/ci/prow-deploy/kustom/base/configs/current/orgs/orgs.yaml).
It includes the [Maintainers of KubeVirt](https://github.com/kubevirt/community/blob/main/MAINTAINERS.md)
and additional trusted contributors, and is supported by subject matter experts
from KubeVirt SIGs and by security teams of involved vendors.

List of involved vendor security teams:
- Red Hat <secalert@redhat.com>
- SUSE <psirt@suse.com>
- Google <vulncc-ext-feed@google.com>

## Alternate Reporting Mechanism

If you are unable to use GitHub private vulnerability reporting, or the
affected repository does not have it enabled, disclose the details to our
dedicated email address:

cncf-kubevirt-security@lists.cncf.io
