# PreBoot Plugin Hook Unit Testing Notes

## Scope
Unit tests for PreBoot launcher plugin hooks live in pkg/virt-launcher/virtwrap/plugins/pre_boot_test.go, covering:
- Skipping hook execution and artifact resolution when a plugin-level Condition evaluates to alse
- Returning an error without invoking the hook when a plugin-level Condition fails to compile
- Running hooks in alphabetical plugin name order while resolving artifact paths once

## Local Development Note (Windows)
If local Go builds on Windows hit cgo errors due to a 32-bit MinGW toolchain with md64 Go, run gofmt locally and rely on KubeVirt Prow CI to execute the full pkg/virt-launcher/virtwrap/plugins test suite.
